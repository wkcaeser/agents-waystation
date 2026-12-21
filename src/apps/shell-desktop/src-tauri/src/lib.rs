use serde::{Deserialize, Serialize};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use tauri::webview::PageLoadEvent;
use tauri::{
    AppHandle, LogicalPosition, LogicalSize, Manager, State, WebviewBuilder, WebviewUrl,
    WebviewWindowBuilder, WindowEvent,
};
use tauri_plugin_opener::OpenerExt;
use tauri_plugin_shell::process::CommandChild;
use tauri_plugin_shell::ShellExt;

mod trust;
use trust::{
    decide_connector_start, is_login_path, navigation_allowed, normalize_server_origin,
    pairing_matches_server, parse_connector_state, persistable_server_origin,
    server_origin_allowed, trusted_content_origin, trusted_logout_origin, ConnectorBlockReason,
    ConnectorStartDecision, ConnectorStartMode, ConnectorTokenState,
};

#[cfg(desktop)]
use tauri::menu::{Menu, MenuItem, PredefinedMenuItem};
#[cfg(desktop)]
use tauri::tray::{MouseButton, MouseButtonState, TrayIconBuilder, TrayIconEvent};

const STATE_POISONED: &str = "connector state poisoned";
const CONNECTOR_SIDECAR: &str = "waystation-connector";

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize)]
#[serde(rename_all = "lowercase")]
enum ConnectorPhase {
    #[default]
    Stopped,
    Starting,
    Running,
    Error,
}

/// Sidecar lifecycle snapshot returned to the React shell. The device token is
/// deliberately absent: it belongs to the connector process, never the WebView
/// (ADR-0012, spec 0022).
#[derive(Clone, Debug, Default, Serialize)]
#[serde(rename_all = "camelCase")]
struct ConnectorStatus {
    status: ConnectorPhase,
    pid: Option<u32>,
    error: Option<String>,
}

impl ConnectorStatus {
    fn starting() -> Self {
        Self {
            status: ConnectorPhase::Starting,
            pid: None,
            error: None,
        }
    }

    fn running(pid: u32) -> Self {
        Self {
            status: ConnectorPhase::Running,
            pid: Some(pid),
            error: None,
        }
    }

    fn stopped() -> Self {
        Self::default()
    }

    fn error(message: impl Into<String>) -> Self {
        Self {
            status: ConnectorPhase::Error,
            pid: None,
            error: Some(message.into()),
        }
    }
}

#[derive(Default)]
struct Connector {
    child: Option<CommandChild>,
    status: ConnectorStatus,
    /// Last stderr line from the sidecar, used to explain a failed start
    /// (for example "connector is not paired").
    last_stderr: Option<String>,
    /// Monotonic token that lets a replaced process ignore its own Terminated
    /// event instead of overwriting the status of a newer child.
    generation: u64,
}

#[derive(Clone, Default)]
struct ConnectorState(Arc<Mutex<Connector>>);

/// Serializes Connector start attempts between the background monitor and the
/// manual reconnect command. The flag is held from before the slow pairing-code
/// POST until the sidecar spawn has finished, so both paths cannot mint pairing
/// codes or spawn sidecars concurrently.
#[derive(Clone, Default)]
struct ConnectorAttempt(Arc<AtomicBool>);

struct ConnectorAttemptGuard(Arc<AtomicBool>);

impl Drop for ConnectorAttemptGuard {
    fn drop(&mut self) {
        self.0.store(false, Ordering::SeqCst);
    }
}

fn begin_connector_attempt(flag: &Arc<AtomicBool>) -> Option<ConnectorAttemptGuard> {
    flag.compare_exchange(false, true, Ordering::SeqCst, Ordering::SeqCst)
        .ok()
        .map(|_| ConnectorAttemptGuard(flag.clone()))
}

/// Contention policy when another attempt already holds the slot: the monitor
/// skips silently (it will observe status/backoff on its next tick), while an
/// explicit user reconnect reports a transient error without touching the
/// in-progress attempt.
fn connector_attempt_contention(explicit: bool) -> Result<(), String> {
    if explicit {
        Err("connector start is already in progress; try again".to_string())
    } else {
        Ok(())
    }
}

/// Locally persisted launch preferences (settings.json in the app config
/// directory). `auto_start` and `silent_start` default to off; the connector's
/// hidden login entry is on unless the user turns it off.
#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase", default)]
struct Settings {
    auto_start: bool,
    silent_start: bool,
    /// Last server the main window was handed to. Persisting it lets the next
    /// launch re-open that server directly (the server cookie decides whether
    /// this is an automatic login or its login page).
    server_url: String,
    /// Last server the shell is willing to resume automatically after an
    /// explicit hand-off (for example after sign-out, when `server_url` is
    /// cleared but the Connect screen still resumes the remembered server).
    /// This is a resume grant only: it never starts the Connector and never
    /// becomes the configured server by itself.
    last_server_url: String,
}

impl Default for Settings {
    fn default() -> Self {
        Self {
            auto_start: false,
            silent_start: false,
            server_url: String::new(),
            last_server_url: String::new(),
        }
    }
}

#[derive(Default)]
struct SettingsState(Mutex<Settings>);

/// The workspace URL the user was on before "Change server", so an accidental
/// switch can be undone without signing in again.
#[derive(Default)]
struct PreviousServerState(Mutex<Option<String>>);

/// Set once the user asked to quit for real; window close requests are then
/// allowed through instead of being turned into a hide-to-tray.
#[derive(Default)]
struct ExitState(AtomicBool);

/// A server origin the bundled Connect screen authorized for the current
/// hand-off (sign-out clears the configured server, but the Connect screen's
/// automatic resume still has to reach the saved server). Runtime-only and
/// replaced/cleared by the shell; remote pages cannot set it.
#[derive(Default)]
struct NavigationTrustState(Mutex<Option<String>>);

/// Shell-owned record of which server origin the local Connector token was
/// paired with. State lives next to the settings file with user-only
/// permissions.
#[derive(Clone, Debug, Deserialize, Serialize)]
struct PairingRecord {
    server: String,
}

fn request_exit(app: &AppHandle) {
    app.state::<ExitState>().0.store(true, Ordering::SeqCst);
    app.exit(0);
}

/// The native popup menu used by the title bar. The WebView's own HTML cannot
/// draw over the content child webview, so the menu is a real Win32/macOS menu
/// owned by the app and kept alive for its lifetime.
#[cfg(desktop)]
#[derive(Default)]
struct AppMenuState(Mutex<Option<Menu<tauri::Wry>>>);

#[cfg(desktop)]
fn build_app_menu(app: &AppHandle) -> Result<Menu<tauri::Wry>, String> {
    let settings = MenuItem::with_id(app, "app-settings", "设置…", true, None::<&str>)
        .map_err(|error| error.to_string())?;
    let server = MenuItem::with_id(app, "app-server", "更改服务器…", true, None::<&str>)
        .map_err(|error| error.to_string())?;
    let separator = PredefinedMenuItem::separator(app).map_err(|error| error.to_string())?;
    let hide = MenuItem::with_id(app, "app-hide", "隐藏到托盘", true, None::<&str>)
        .map_err(|error| error.to_string())?;
    let quit = MenuItem::with_id(app, "app-quit", "退出", true, None::<&str>)
        .map_err(|error| error.to_string())?;
    Menu::with_items(app, &[&settings, &server, &separator, &hide, &quit])
        .map_err(|error| error.to_string())
}

#[cfg(desktop)]
fn install_app_menu(app: &tauri::App) -> Result<(), String> {
    let menu = build_app_menu(app.handle())?;
    app.manage(AppMenuState(Mutex::new(Some(menu))));
    app.on_menu_event(|app, event| match event.id().as_ref() {
        "app-settings" => {
            let app = app.clone();
            tauri::async_runtime::spawn(async move {
                let _ = open_settings(app).await;
            });
        }
        "app-server" => {
            let app = app.clone();
            tauri::async_runtime::spawn(async move {
                let _ = open_connect(app).await;
            });
        }
        "app-hide" => {
            if let Some(window) = app.get_window("main") {
                let _ = window.hide();
            }
        }
        "app-quit" => request_exit(app),
        _ => {}
    });
    Ok(())
}

/// Show the title-bar menu at a window-relative CSS pixel position.
#[tauri::command]
async fn show_app_menu(app: AppHandle, x: f64, y: f64) -> Result<(), String> {
    #[cfg(desktop)]
    {
        use tauri::menu::ContextMenu;
        let window = app
            .get_window("main")
            .ok_or_else(|| "main window unavailable".to_string())?;
        let state = app.state::<AppMenuState>();
        let guard = state
            .0
            .lock()
            .map_err(|_| "app menu state poisoned".to_string())?;
        let menu = guard
            .as_ref()
            .ok_or_else(|| "app menu unavailable".to_string())?;
        menu.popup_at(window, LogicalPosition::new(x, y))
            .map_err(|error| error.to_string())
    }
    #[cfg(not(desktop))]
    {
        let _ = (app, x, y);
        Err("the app menu is only available in the desktop app".to_string())
    }
}

fn settings_path(app: &AppHandle) -> Result<std::path::PathBuf, String> {
    app.path()
        .app_config_dir()
        .map(|dir| dir.join("settings.json"))
        .map_err(|error| format!("settings directory unavailable: {error}"))
}

fn load_settings(app: &AppHandle) -> Settings {
    let Ok(path) = settings_path(app) else {
        return Settings::default();
    };
    let mut settings: Settings = std::fs::read_to_string(path)
        .ok()
        .and_then(|raw| serde_json::from_str(&raw).ok())
        .unwrap_or_default();
    let rejected = !settings.server_url.trim().is_empty()
        && normalize_server_origin(&settings.server_url).is_none();
    if sanitize_settings(&mut settings) {
        if rejected {
            eprintln!(
                "[settings] ignoring a remembered server that is not allowed by the HTTPS/loopback policy"
            );
        }
        let _ = save_settings(app, &settings);
    }
    settings
}

/// Applies the shell's server-URL policy to persisted settings. A legacy
/// `http://` LAN server (or any malformed origin) is dropped so the next launch
/// falls back to the Connect screen instead of loading cleartext content;
/// `last_server_url` is kept aligned with the configured server while one is
/// set. Returns true when the caller should persist the sanitized settings.
fn sanitize_settings(settings: &mut Settings) -> bool {
    let mut changed = false;
    let configured = normalize_server_origin(&settings.server_url);
    if configured.is_none() && !settings.server_url.trim().is_empty() {
        settings.server_url.clear();
        changed = true;
    }
    if let Some(origin) = configured {
        if settings.last_server_url != origin {
            settings.last_server_url = origin;
            changed = true;
        }
    } else if settings.last_server_url.trim().is_empty()
        || normalize_server_origin(&settings.last_server_url).is_none()
    {
        if !settings.last_server_url.trim().is_empty() {
            settings.last_server_url.clear();
            changed = true;
        }
    } else if let Some(origin) = normalize_server_origin(&settings.last_server_url) {
        // Store the canonical origin; a path in a legacy resume entry is not
        // needed for the navigation hand-off.
        if settings.last_server_url != origin {
            settings.last_server_url = origin;
            changed = true;
        }
    }
    changed
}

fn write_private_file(path: &std::path::Path, raw: &str) -> Result<(), String> {
    if let Some(dir) = path.parent() {
        std::fs::create_dir_all(dir).map_err(|error| format!("create settings dir: {error}"))?;
    }
    #[cfg(unix)]
    {
        use std::io::Write;
        use std::os::unix::fs::{OpenOptionsExt, PermissionsExt};
        let mut options = std::fs::OpenOptions::new();
        options.write(true).create(true).truncate(true).mode(0o600);
        let mut file = options
            .open(path)
            .map_err(|error| format!("open {}: {error}", path.display()))?;
        // Tighten an already existing file as well; `mode` only applies when
        // creating a new file.
        file.set_permissions(std::fs::Permissions::from_mode(0o600))
            .map_err(|error| format!("secure {}: {error}", path.display()))?;
        file.write_all(raw.as_bytes())
            .map_err(|error| format!("write {}: {error}", path.display()))
    }
    #[cfg(not(unix))]
    {
        std::fs::write(path, raw).map_err(|error| format!("write {}: {error}", path.display()))
    }
}

fn save_settings(app: &AppHandle, settings: &Settings) -> Result<(), String> {
    let path = settings_path(app)?;
    let raw = serde_json::to_string_pretty(settings)
        .map_err(|error| format!("encode settings: {error}"))?;
    write_private_file(&path, &raw).map_err(|error| format!("write settings: {error}"))
}

/// Windows login entries. The app uses the per-user Run key (no admin rights,
/// launch arguments can carry `--silent`). The connector is a console binary,
/// so a hidden WScript launcher in the user Startup folder keeps it windowless.
#[cfg(windows)]
mod launch_entries {
    use std::path::Path;

    use winreg::enums::HKEY_CURRENT_USER;
    use winreg::RegKey;

    pub const RUN_KEY: &str = r"Software\Microsoft\Windows\CurrentVersion\Run";
    pub const RUN_VALUE: &str = "Agents Waystation";

    pub fn set_app_autostart(exe: &Path, enabled: bool, silent: bool) -> Result<(), String> {
        let hkcu = RegKey::predef(HKEY_CURRENT_USER);
        let (run, _) = hkcu
            .create_subkey(RUN_KEY)
            .map_err(|error| format!("open Run key: {error}"))?;
        if enabled {
            let mut command = format!("\"{}\"", exe.display());
            if silent {
                command.push_str(" --silent");
            }
            run.set_value(RUN_VALUE, &command)
                .map_err(|error| format!("write Run key: {error}"))?;
        } else {
            let _ = run.delete_value(RUN_VALUE);
        }
        Ok(())
    }
}

fn apply_settings(settings: &Settings) -> Result<(), String> {
    #[cfg(windows)]
    {
        let exe = std::env::current_exe().map_err(|error| format!("app path: {error}"))?;
        launch_entries::set_app_autostart(&exe, settings.auto_start, settings.silent_start)?;
    }
    #[cfg(not(windows))]
    {
        let _ = settings;
    }
    Ok(())
}

fn started_silently() -> bool {
    std::env::args().any(|arg| arg == "--silent")
}

#[cfg(desktop)]
fn show_main_window(app: &AppHandle) {
    // The shell window hosts the child "content" webview as well as its own
    // webview, and Tauri's WebviewWindow lookup treats a window whose webviews
    // have different labels as "not a webview window", so
    // `get_webview_window("main")` returns None once the content webview exists.
    // The plain window handle is the reliable lookup for showing it again.
    let Some(window) = app.get_window("main") else {
        return;
    };
    let _ = window.show();
    let _ = window.unminimize();
    let _ = window.set_focus();
    // A tray click is forwarded by the shell, so Windows may still refuse the
    // foreground change; the topmost toggle forces the restored window to the
    // front without leaving it pinned above everything.
    #[cfg(windows)]
    {
        let _ = window.set_always_on_top(true);
        let _ = window.set_always_on_top(false);
    }
}

fn open_settings_window(app: &AppHandle) -> Result<(), String> {
    #[cfg(not(desktop))]
    {
        let _ = app;
        return Err("local settings are only available in the desktop app".to_string());
    }
    #[cfg(desktop)]
    {
        if let Some(window) = app.get_webview_window("settings") {
            let _ = window.show();
            let _ = window.set_focus();
            return Ok(());
        }
        WebviewWindowBuilder::new(app, "settings", WebviewUrl::App("settings.html".into()))
            .title("Agents Waystation 设置")
            .inner_size(520.0, 820.0)
            .min_inner_size(460.0, 600.0)
            .build()
            .map_err(|error| format!("open settings window: {error}"))?;
        Ok(())
    }
}

const TITLEBAR_HEIGHT: f64 = 38.0;

/// The frameless shell window owns only the title bar; everything the user
/// interacts with lives in the `content` child webview below it.
#[cfg(desktop)]
fn content_webview(app: &AppHandle) -> Option<tauri::Webview> {
    app.get_webview("content")
}

#[cfg(desktop)]
fn browser_url(raw: &str) -> WebviewUrl {
    match raw.parse::<tauri::Url>() {
        Ok(url) => WebviewUrl::External(url),
        Err(_) => WebviewUrl::App("connect.html".into()),
    }
}

/// Creates the content child webview that fills the window below the title bar
/// and keeps it sized with the window.
#[cfg(desktop)]
fn create_content(app: &AppHandle, server_url: &str) -> Result<(), String> {
    let window = app
        .get_window("main")
        .ok_or_else(|| "main window unavailable".to_string())?;
    let size = window
        .inner_size()
        .map_err(|error| format!("window size: {error}"))?;
    let scale = window
        .scale_factor()
        .map_err(|error| format!("window scale: {error}"))?;
    let width = size.width as f64 / scale;
    let height = size.height as f64 / scale;
    let url = if server_url.is_empty() {
        WebviewUrl::App("connect.html".into())
    } else {
        browser_url(server_url)
    };
    // Defense in depth: the content webview runs the remote Waystation client
    // with the remote capability. Keep its top-level document on the
    // user-configured server origin (or the bundled local pages); the local
    // Connect screen can authorize the exact server it is handing off to.
    let guard_app = app.clone();
    let builder = WebviewBuilder::new("content", url).on_navigation(move |target| {
        let configured = guard_app
            .state::<SettingsState>()
            .0
            .lock()
            .map(|settings| settings.server_url.clone())
            .unwrap_or_default();
        let authorized = guard_app
            .state::<NavigationTrustState>()
            .0
            .lock()
            .ok()
            .and_then(|trusted| trusted.clone());
        navigation_allowed(&configured, authorized.as_deref(), target)
    });
    window
        .add_child(
            builder,
            LogicalPosition::new(0.0, TITLEBAR_HEIGHT),
            LogicalSize::new(width, (height - TITLEBAR_HEIGHT).max(1.0)),
        )
        .map_err(|error| format!("create content webview: {error}"))?;

    let handle = app.clone();
    window.on_window_event(move |event| match event {
        WindowEvent::Resized(size) => {
            if let Some(webview) = handle.get_webview("content") {
                let scale = handle
                    .get_window("main")
                    .and_then(|window| window.scale_factor().ok())
                    .unwrap_or(1.0);
                let width = size.width as f64 / scale;
                let height = size.height as f64 / scale;
                let _ = webview.set_position(LogicalPosition::new(0.0, TITLEBAR_HEIGHT));
                let _ =
                    webview.set_size(LogicalSize::new(width, (height - TITLEBAR_HEIGHT).max(1.0)));
            }
        }
        WindowEvent::CloseRequested { api, .. } => {
            // Closing the window parks the app in the tray; only the explicit
            // quit action terminates it.
            if !handle.state::<ExitState>().0.load(Ordering::SeqCst) {
                api.prevent_close();
                if let Some(window) = handle.get_window("main") {
                    let _ = window.hide();
                }
            }
        }
        _ => {}
    });
    Ok(())
}

fn connect_page_url() -> Result<tauri::Url, String> {
    // WebView2 (Windows) and the Android WebView serve bundled assets from
    // http://tauri.localhost; WebKitGTK and WKWebView (macOS/iOS) use
    // tauri://localhost.
    #[cfg(any(windows, target_os = "android"))]
    const ORIGIN: &str = "http://tauri.localhost";
    #[cfg(not(any(windows, target_os = "android")))]
    const ORIGIN: &str = "tauri://localhost";
    let raw = format!("{ORIGIN}/connect.html");
    raw.parse::<tauri::Url>()
        .map_err(|error| format!("build connect url: {error}"))
}

/// Sends the main window back to the bundled server picker. Used by the tray
/// menu so the address can still be changed after the shell handed the window
/// to a server (the picker itself is only shown at launch).
/// Opens an http(s) link in the system browser.
///
/// The remote Waystation client cannot call the shell plugin directly (its
/// capability is intentionally minimal), and letting the WebView's
/// `window.open` fall through to the plugin is denied by the ACL. The client
/// therefore redirects external links to this app command, which validates the
/// scheme and hands the URL to the OS default browser through the opener
/// plugin. Application commands are available to every webview without
/// widening plugin permissions.
#[tauri::command]
async fn open_external(app: AppHandle, url: String) -> Result<(), String> {
    let parsed = tauri::Url::parse(url.trim()).map_err(|error| format!("invalid url: {error}"))?;
    if parsed.scheme() != "http" && parsed.scheme() != "https" {
        return Err("only http(s) links can be opened".to_string());
    }
    app.opener()
        .open_url(parsed.as_str(), None::<&str>)
        .map_err(|error| error.to_string())
}

#[tauri::command]
async fn open_connect(app: AppHandle) -> Result<(), String> {
    #[cfg(not(desktop))]
    {
        let _ = app;
        return Err("server switching is only available in the desktop app".to_string());
    }
    #[cfg(desktop)]
    {
        let window = app
            .get_window("main")
            .ok_or_else(|| "main window unavailable".to_string())?;
        let content =
            content_webview(&app).ok_or_else(|| "content webview unavailable".to_string())?;
        // Remember the workspace so the Connect screen can offer a way back.
        if let Ok(url) = content.url() {
            if matches!(url.scheme(), "http" | "https") && url.host_str() != Some("tauri.localhost")
            {
                if let Ok(mut previous) = app.state::<PreviousServerState>().0.lock() {
                    *previous = Some(url.to_string());
                }
            } else if let Ok(mut previous) = app.state::<PreviousServerState>().0.lock() {
                // Already on the local Connect page: there is no workspace to
                // return to, so a stale entry must not offer one.
                *previous = None;
            }
        }
        // `pick=1` stops the Connect screen from automatically resuming the
        // saved server, so the picker stays on screen; `change=1` makes the
        // screen offer a return to the previous workspace.
        clear_navigation_trust(&app);
        let mut target = connect_page_url()?;
        target.set_query(Some("pick=1&change=1"));
        content
            .navigate(target)
            .map_err(|error| format!("navigate to connect page: {error}"))?;
        let _ = window.show();
        let _ = window.set_focus();
        Ok(())
    }
}

#[cfg(desktop)]
fn build_tray(app: &AppHandle) -> Result<(), String> {
    let show = MenuItem::with_id(app, "show", "打开主界面", true, None::<&str>)
        .map_err(|error| error.to_string())?;
    let server = MenuItem::with_id(app, "server", "更改服务器…", true, None::<&str>)
        .map_err(|error| error.to_string())?;
    let settings = MenuItem::with_id(app, "settings", "设置…", true, None::<&str>)
        .map_err(|error| error.to_string())?;
    let separator = PredefinedMenuItem::separator(app).map_err(|error| error.to_string())?;
    let quit = MenuItem::with_id(app, "quit", "退出", true, None::<&str>)
        .map_err(|error| error.to_string())?;
    let menu = Menu::with_items(app, &[&show, &server, &settings, &separator, &quit])
        .map_err(|error| error.to_string())?;

    let mut builder = TrayIconBuilder::with_id("main-tray")
        .menu(&menu)
        .show_menu_on_left_click(false)
        .on_menu_event(|app, event| match event.id().as_ref() {
            "show" => show_main_window(app),
            "server" => {
                let app = app.clone();
                tauri::async_runtime::spawn(async move {
                    let _ = open_connect(app).await;
                });
            }
            "settings" => {
                let app = app.clone();
                tauri::async_runtime::spawn(async move {
                    let _ = open_settings(app).await;
                });
            }
            "quit" => request_exit(app),
            _ => {}
        })
        .on_tray_icon_event(|tray, event| {
            if let TrayIconEvent::Click {
                button: MouseButton::Left,
                button_state: MouseButtonState::Up,
                ..
            } = event
            {
                show_main_window(tray.app_handle());
            }
        });
    if let Some(icon) = app.default_window_icon() {
        builder = builder.icon(icon.clone());
    }
    builder.build(app).map_err(|error| error.to_string())?;
    Ok(())
}

fn set_status_if_current(shared: &Arc<Mutex<Connector>>, generation: u64, status: ConnectorStatus) {
    if let Ok(mut connector) = shared.lock() {
        if connector.generation == generation {
            connector.status = status;
        }
    }
}

fn terminated_status(code: Option<i32>, signal: Option<i32>) -> ConnectorStatus {
    match (code, signal) {
        (Some(0), _) | (None, None) => ConnectorStatus::stopped(),
        (Some(code), _) => ConnectorStatus::error(format!("connector exited with code {code}")),
        (None, Some(signal)) => {
            ConnectorStatus::error(format!("connector terminated by signal {signal}"))
        }
    }
}

#[tauri::command]
async fn start_connector(
    app: tauri::AppHandle,
    state: State<'_, ConnectorState>,
    server_url: String,
    pair_code: String,
) -> Result<(), String> {
    let server =
        normalize_server_origin(&server_url).ok_or_else(|| "invalid server url".to_string())?;
    if configured_server_origin(&app).as_deref() != Some(server.as_str()) {
        return Err("server is not the configured server".to_string());
    }
    if pair_code.trim().is_empty() {
        let token = connector_token_state();
        if !token.token_present
            || !pairing_matches_server(token.server.as_deref(), &server)
            || !pairing_matches_server(load_paired_server(&app).as_deref(), &server)
        {
            return Err(
                "connector pairing belongs to another server; re-pair required".to_string(),
            );
        }
    }
    let attempt_flag = app.state::<ConnectorAttempt>().0.clone();
    let Some(_attempt_guard) = begin_connector_attempt(&attempt_flag) else {
        return Err("connector start is already in progress".to_string());
    };
    start_connector_impl(app, state.0.clone(), server, pair_code).await
}

async fn start_connector_impl(
    app: tauri::AppHandle,
    shared: Arc<Mutex<Connector>>,
    server_url: String,
    pair_code: String,
) -> Result<(), String> {
    let (generation, previous) = {
        let mut connector = shared.lock().map_err(|_| STATE_POISONED)?;
        connector.generation = connector.generation.wrapping_add(1);
        connector.status = ConnectorStatus::starting();
        connector.last_stderr = None;
        (connector.generation, connector.child.take())
    };
    if let Some(child) = previous {
        let _ = child.kill();
    }

    let sidecar = match app.shell().sidecar(CONNECTOR_SIDECAR) {
        Ok(sidecar) => sidecar,
        Err(error) => {
            let message = format!("connector sidecar unavailable: {error}");
            set_status_if_current(&shared, generation, ConnectorStatus::error(message.clone()));
            return Err(message);
        }
    };
    let mut args = vec!["--server", server_url.as_str(), "--host-kind", "desktop"];
    if !pair_code.trim().is_empty() {
        args.extend(["--pair-code", pair_code.as_str()]);
    }
    let (mut events, child) = match sidecar.args(args).spawn() {
        Ok(spawned) => spawned,
        Err(error) => {
            let message = format!("could not start connector: {error}");
            set_status_if_current(&shared, generation, ConnectorStatus::error(message.clone()));
            return Err(message);
        }
    };
    let pid = child.pid();

    let mut child = Some(child);
    {
        let mut connector = shared.lock().map_err(|_| STATE_POISONED)?;
        if connector.generation == generation {
            connector.child = child.take();
            connector.status = ConnectorStatus::running(pid);
        }
    }
    if let Some(child) = child {
        // A newer start/stop won the race; never leave a second sidecar alive.
        let _ = child.kill();
        return Err("connector start was superseded".to_string());
    }

    tauri::async_runtime::spawn(async move {
        while let Some(event) = events.recv().await {
            match event {
                tauri_plugin_shell::process::CommandEvent::Stdout(line) => {
                    // Keep the sidecar log on stderr so a launch failure can be
                    // captured when the app itself is started with a redirect.
                    eprintln!("[connector] {}", String::from_utf8_lossy(&line));
                }
                tauri_plugin_shell::process::CommandEvent::Stderr(line) => {
                    let text = String::from_utf8_lossy(&line).to_string();
                    eprintln!("[connector] {text}");
                    if let Ok(mut connector) = shared.lock() {
                        if connector.generation == generation {
                            connector.last_stderr = Some(text);
                        }
                    }
                }
                tauri_plugin_shell::process::CommandEvent::Error(error) => {
                    eprintln!("[connector] event error: {error}");
                }
                tauri_plugin_shell::process::CommandEvent::Terminated(payload) => {
                    eprintln!(
                        "[connector] terminated: code={:?} signal={:?}",
                        payload.code, payload.signal
                    );
                    if let Ok(mut connector) = shared.lock() {
                        if connector.generation == generation
                            && connector.child.as_ref().map(|child| child.pid()) == Some(pid)
                        {
                            connector.child.take();
                            let mut status = terminated_status(payload.code, payload.signal);
                            if payload.code != Some(0) {
                                if let Some(stderr) = connector.last_stderr.clone() {
                                    let message = stderr.trim();
                                    if !message.is_empty() {
                                        status = ConnectorStatus::error(message);
                                    }
                                }
                            }
                            connector.status = status;
                        }
                    }
                    break;
                }
                _ => {}
            }
        }
    });

    Ok(())
}

fn connector_state_path() -> Option<std::path::PathBuf> {
    let home = std::env::var_os("USERPROFILE").or_else(|| std::env::var_os("HOME"))?;
    Some(
        std::path::PathBuf::from(home)
            .join(".waystation")
            .join("connector")
            .join("state.json"),
    )
}

/// Reads the Connector's token provenance (`token` + `serverUrl`) from its
/// state file. Provenance is part of the trust decision: a token is reused only
/// for the server recorded next to it, never for the shell's current server
/// just because both a token and a pairing record exist.
fn connector_token_state() -> ConnectorTokenState {
    let Some(path) = connector_state_path() else {
        return ConnectorTokenState::default();
    };
    match std::fs::read_to_string(path) {
        Ok(raw) => parse_connector_state(&raw),
        Err(_) => ConnectorTokenState::default(),
    }
}

fn pairing_record_path(app: &AppHandle) -> Result<std::path::PathBuf, String> {
    app.path()
        .app_config_dir()
        .map(|dir| dir.join("connector-pairing.json"))
        .map_err(|error| format!("pairing state directory unavailable: {error}"))
}

fn load_paired_server(app: &AppHandle) -> Option<String> {
    let path = pairing_record_path(app).ok()?;
    let raw = std::fs::read_to_string(path).ok()?;
    let record: PairingRecord = serde_json::from_str(&raw).ok()?;
    let server = record.server.trim();
    if server.is_empty() {
        None
    } else {
        Some(server.to_string())
    }
}

fn save_paired_server(app: &AppHandle, server: &str) -> Result<(), String> {
    let origin =
        normalize_server_origin(server).ok_or_else(|| "invalid server origin".to_string())?;
    let raw = serde_json::to_string_pretty(&PairingRecord { server: origin })
        .map_err(|error| format!("encode connector pairing: {error}"))?;
    let path = pairing_record_path(app)?;
    write_private_file(&path, &raw).map_err(|error| format!("write connector pairing: {error}"))
}

/// Mirrors a proven Connector token into the shell-owned pairing record. The
/// record is never written ahead of a token: only a token whose own
/// `serverUrl` matches the configured server can establish (or repair) the
/// record, so a failed pairing attempt cannot make an old token look valid for
/// a new server.
fn sync_pairing_record(app: &AppHandle) {
    let Some(configured) = configured_server_origin(app) else {
        return;
    };
    let token = connector_token_state();
    if !token.token_present {
        return;
    }
    if !pairing_matches_server(token.server.as_deref(), &configured) {
        return;
    }
    let stored = load_paired_server(app).and_then(|server| normalize_server_origin(&server));
    if stored.as_deref() != Some(configured.as_str()) {
        let _ = save_paired_server(app, &configured);
    }
}

fn clear_navigation_trust(app: &AppHandle) {
    if let Ok(mut trusted) = app.state::<NavigationTrustState>().0.lock() {
        *trusted = None;
    }
}

fn configured_server_origin(app: &AppHandle) -> Option<String> {
    app.state::<SettingsState>()
        .0
        .lock()
        .ok()
        .and_then(|settings| normalize_server_origin(&settings.server_url))
}

/// Snapshot surfaced to the local settings window so it can explain why the
/// Connector is not running (for example after the server was changed).
#[derive(Clone, Debug, Default, Serialize)]
#[serde(rename_all = "camelCase")]
struct ConnectorPairing {
    configured_server: Option<String>,
    paired_server: Option<String>,
    paired: bool,
    needs_repair: bool,
}

fn connector_pairing_info(app: &AppHandle) -> ConnectorPairing {
    sync_pairing_record(app);
    let configured = configured_server_origin(app);
    let stored_pairing = load_paired_server(app);
    let paired_server = stored_pairing.as_deref().and_then(normalize_server_origin);
    let token = connector_token_state();
    let has_token = token.token_present;
    let token_matches = configured
        .as_deref()
        .is_some_and(|configured| pairing_matches_server(token.server.as_deref(), configured));
    let pairing_matches = configured
        .as_deref()
        .is_some_and(|configured| pairing_matches_server(paired_server.as_deref(), configured));
    let paired = has_token && token_matches && pairing_matches;
    // A token whose provenance is another/unknown server, a record for another
    // server, or a token with no matching record all require the explicit
    // reconnect action.
    let needs_repair = configured.is_some()
        && if has_token {
            !paired
        } else {
            stored_pairing.is_some() && !pairing_matches
        };
    ConnectorPairing {
        configured_server: configured,
        paired_server,
        paired,
        needs_repair,
    }
}

/// Reports whether this machine holds a Connector pairing for the currently
/// configured server, so the settings panel can explain a failed auto-start as
/// "未配对" instead of a raw exit code.
#[tauri::command]
fn connector_paired(app: AppHandle) -> bool {
    connector_pairing_info(&app).paired
}

#[tauri::command]
fn connector_pairing(app: AppHandle) -> ConnectorPairing {
    connector_pairing_info(&app)
}

#[cfg(desktop)]
fn content_workspace(app: &AppHandle) -> Option<(String, tauri::Url)> {
    let configured = configured_server_origin(app)?;
    let webview = app.get_webview("content")?;
    let url = webview.url().ok()?;
    if is_login_path(&url) {
        return None;
    }
    let origin = trusted_content_origin(&configured, &url)?;
    Some((origin, url))
}

/// Origin of the content webview only when it matches the user-configured
/// server and is on a workspace route (not login/register/portal).
#[cfg(desktop)]
fn content_server(app: &AppHandle) -> Option<String> {
    content_workspace(app).map(|(origin, _)| origin)
}

#[cfg(desktop)]
fn cookie_header_for(app: &AppHandle, server: &str) -> Option<String> {
    let webview = app.get_webview("content")?;
    let url = server.parse::<tauri::Url>().ok()?;
    // Reading cookies from a background thread is the documented workaround for
    // the WebView2 deadlock on the main thread.
    let cookies = webview.cookies_for_url(url).ok()?;
    let mut parts = Vec::new();
    for cookie in cookies {
        if cookie.name().starts_with("ws_") {
            parts.push(format!("{}={}", cookie.name(), cookie.value()));
        }
    }
    if parts.is_empty() {
        None
    } else {
        Some(parts.join("; "))
    }
}

#[cfg(desktop)]
fn create_pairing_code(server: &str, cookie: &str) -> Result<String, String> {
    let url = format!(
        "{}/api/v1/devices/pairing-code",
        server.trim_end_matches('/')
    );
    // The monitor/UI thread calling this must never hang on a stalled server:
    // ureq defaults to no read/write timeout.
    let agent = ureq::builder()
        .timeout(std::time::Duration::from_secs(15))
        .timeout_connect(std::time::Duration::from_secs(10))
        .build();
    let response = agent
        .post(&url)
        .set("Cookie", cookie)
        .call()
        .map_err(|error| match error {
            ureq::Error::Status(code, response) => {
                format!(
                    "pairing code request failed: HTTP {code} {}",
                    response.status_text()
                )
            }
            other => format!("pairing code request failed: {other}"),
        })?;
    let value: serde_json::Value = response
        .into_json()
        .map_err(|error| format!("pairing code response: {error}"))?;
    value
        .get("code")
        .and_then(|code| code.as_str())
        .map(|code| code.to_string())
        .ok_or_else(|| "pairing code response is missing code".to_string())
}

#[cfg(desktop)]
fn stop_connector_now(app: &AppHandle) {
    let shared = app.state::<ConnectorState>().0.clone();
    let Ok(mut connector) = shared.lock() else {
        return;
    };
    connector.generation = connector.generation.wrapping_add(1);
    if let Some(child) = connector.child.take() {
        let _ = child.kill();
    }
    connector.status = ConnectorStatus::stopped();
}

#[cfg(desktop)]
fn fail_connector(shared: &Arc<Mutex<Connector>>, message: String) -> String {
    if let Ok(mut connector) = shared.lock() {
        if !matches!(
            connector.status.status,
            ConnectorPhase::Running | ConnectorPhase::Starting
        ) {
            connector.generation = connector.generation.wrapping_add(1);
            connector.status = ConnectorStatus::error(message.clone());
        }
    }
    message
}

fn connector_block_message(reason: ConnectorBlockReason) -> &'static str {
    match reason {
        ConnectorBlockReason::NoConfiguredServer => "no server configured",
        ConnectorBlockReason::ContentOriginNotTrusted => "content is not on the configured server",
        ConnectorBlockReason::PairingNeedsExplicitRepair => {
            "connector pairing belongs to another server; re-pair required"
        }
    }
}

#[cfg(desktop)]
async fn ensure_connector_running(
    app: &AppHandle,
    server: &str,
    explicit: bool,
) -> Result<(), String> {
    let attempt_flag = app.state::<ConnectorAttempt>().0.clone();
    let Some(_attempt_guard) = begin_connector_attempt(&attempt_flag) else {
        return connector_attempt_contention(explicit);
    };
    let shared = app.state::<ConnectorState>().0.clone();
    if explicit {
        // The manual reconnect must supersede a running or errored Connector,
        // but only after serializing against the monitor.
        stop_connector_now(app);
    } else {
        let connector = shared.lock().map_err(|_| STATE_POISONED)?;
        if matches!(
            connector.status.status,
            ConnectorPhase::Running | ConnectorPhase::Starting
        ) {
            return Ok(());
        }
    }
    let Some(url) = app
        .get_webview("content")
        .and_then(|webview| webview.url().ok())
    else {
        return Err(fail_connector(
            &shared,
            "content webview unavailable".to_string(),
        ));
    };
    if is_login_path(&url) {
        return Err(fail_connector(&shared, "not logged in".to_string()));
    }
    let configured = configured_server_origin(app).unwrap_or_default();
    sync_pairing_record(app);
    let token = connector_token_state();
    let paired_server = load_paired_server(app);
    let decision = decide_connector_start(
        &configured,
        &url,
        token.token_present,
        token.server.as_deref(),
        paired_server.as_deref(),
        explicit,
    );
    match decision {
        ConnectorStartDecision::Blocked(reason) => Err(fail_connector(
            &shared,
            connector_block_message(reason).to_string(),
        )),
        ConnectorStartDecision::Start(mode) => {
            let mut pair_code = String::new();
            if matches!(mode, ConnectorStartMode::Pair) {
                // Do not mint a single-use pairing code when the bundled
                // sidecar cannot be started at all; the monitor would otherwise
                // burn codes (and server rate limit) on every retry.
                if let Err(error) = app.shell().sidecar(CONNECTOR_SIDECAR) {
                    return Err(fail_connector(
                        &shared,
                        format!("connector sidecar unavailable: {error}"),
                    ));
                }
                let cookie = match cookie_header_for(app, server) {
                    Some(cookie) => cookie,
                    None => {
                        return Err(fail_connector(
                            &shared,
                            "no login cookie for the server".to_string(),
                        ))
                    }
                };
                pair_code = match create_pairing_code(server, &cookie) {
                    Ok(code) => code,
                    Err(error) => return Err(fail_connector(&shared, error)),
                };
                // The pairing record is deliberately NOT written here. It is
                // synced from state.json only after the sidecar has persisted
                // a token whose own serverUrl names this server.
            }
            start_connector_impl(app.clone(), shared, server.to_string(), pair_code).await
        }
    }
}

/// Older builds registered a hidden login entry for the Connector. The
/// Connector is now tied to the running app, so remove any leftover entry.
#[cfg(windows)]
fn remove_legacy_connector_entry() {
    if let Some(appdata) = std::env::var_os("APPDATA") {
        let script = std::path::PathBuf::from(appdata)
            .join(r"Microsoft\Windows\Start Menu\Programs\Startup")
            .join("Agents Waystation Connector.vbs");
        let _ = std::fs::remove_file(script);
    }
}

#[cfg(desktop)]
fn next_monitor_retry_delay(current: std::time::Duration) -> std::time::Duration {
    (current.saturating_mul(2)).min(std::time::Duration::from_secs(120))
}

/// The Connector is only allowed to run while the app process is alive and the
/// content webview sits on the configured server's logged-in workspace. A
/// background thread watches that state, starts the Connector (pairing it on
/// first use) and stops it on sign-out or server change. Switching servers
/// leaves an old pairing record behind, which blocks silent re-pairing until
/// the user hits "重连" in the local settings. Retries back off exponentially
/// (12s to 120s) so a stalled server or failing sidecar does not spin.
#[cfg(desktop)]
fn spawn_connector_monitor(app: AppHandle) {
    std::thread::spawn(move || {
        let initial_retry = std::time::Duration::from_secs(12);
        let mut retry_delay = initial_retry;
        let mut running_since: Option<std::time::Instant> = None;
        let mut last_attempt = std::time::Instant::now() - std::time::Duration::from_secs(60);
        loop {
            std::thread::sleep(std::time::Duration::from_secs(5));
            let phase = app
                .state::<ConnectorState>()
                .0
                .lock()
                .map(|connector| connector.status.status)
                .unwrap_or(ConnectorPhase::Stopped);
            match content_server(&app) {
                Some(server) => {
                    if phase == ConnectorPhase::Running {
                        let since = running_since.get_or_insert_with(std::time::Instant::now);
                        if since.elapsed() > std::time::Duration::from_secs(60) {
                            retry_delay = initial_retry;
                        }
                        continue;
                    }
                    running_since = None;
                    if matches!(phase, ConnectorPhase::Stopped | ConnectorPhase::Error) {
                        if last_attempt.elapsed() <= retry_delay {
                            continue;
                        }
                        if phase == ConnectorPhase::Error {
                            retry_delay = next_monitor_retry_delay(retry_delay);
                        }
                        last_attempt = std::time::Instant::now();
                        if let Err(error) = tauri::async_runtime::block_on(
                            ensure_connector_running(&app, &server, false),
                        ) {
                            eprintln!("[connector] monitor: {error}");
                            if phase != ConnectorPhase::Error {
                                retry_delay = next_monitor_retry_delay(retry_delay);
                            }
                        }
                    }
                }
                None => {
                    running_since = None;
                    retry_delay = initial_retry;
                    // Retry immediately when content returns to a server after
                    // having been away from the configured origin.
                    last_attempt = std::time::Instant::now() - std::time::Duration::from_secs(60);
                    if matches!(phase, ConnectorPhase::Running | ConnectorPhase::Starting) {
                        stop_connector_now(&app);
                    }
                }
            }
        }
    });
}

#[tauri::command]
async fn connector_reconnect(app: AppHandle) -> Result<(), String> {
    #[cfg(desktop)]
    {
        let server = content_server(&app)
            .ok_or_else(|| "not logged in on the configured server".to_string())?;
        // `ensure_connector_running` acquires the attempt slot and stops the
        // current sidecar only after it is serialized against the monitor.
        return ensure_connector_running(&app, &server, true).await;
    }
    #[cfg(not(desktop))]
    {
        let _ = app;
        Err("the Connector runs only in the desktop app".to_string())
    }
}

/// Lists the harnesses the bundled Connector can see on this machine
/// (`waystation-connector harness list --json`).
#[tauri::command]
async fn connector_harnesses(app: tauri::AppHandle) -> Result<serde_json::Value, String> {
    let output = app
        .shell()
        .sidecar(CONNECTOR_SIDECAR)
        .map_err(|error| format!("connector sidecar unavailable: {error}"))?
        .args(["harness", "list", "--json"])
        .output()
        .await
        .map_err(|error| format!("run harness list: {error}"))?;
    if !output.status.success() {
        return Err(format!(
            "harness list failed: {}",
            String::from_utf8_lossy(&output.stderr)
        ));
    }
    serde_json::from_slice(&output.stdout).map_err(|error| format!("parse harness list: {error}"))
}

#[tauri::command]
fn connector_status(state: State<'_, ConnectorState>) -> ConnectorStatus {
    match state.0.lock() {
        Ok(connector) => connector.status.clone(),
        Err(_) => ConnectorStatus::error(STATE_POISONED),
    }
}

#[tauri::command]
fn stop_connector(state: State<'_, ConnectorState>) -> Result<(), String> {
    let child = {
        let mut connector = state.0.lock().map_err(|_| STATE_POISONED)?;
        connector.generation = connector.generation.wrapping_add(1);
        let child = connector.child.take();
        connector.status = ConnectorStatus::stopped();
        child
    };
    if let Some(child) = child {
        if let Err(error) = child.kill() {
            let message = format!("could not stop connector: {error}");
            if let Ok(mut connector) = state.0.lock() {
                connector.status = ConnectorStatus::error(message.clone());
            }
            return Err(message);
        }
    }
    Ok(())
}

#[tauri::command]
fn get_settings(state: State<'_, SettingsState>) -> Settings {
    state
        .0
        .lock()
        .map(|settings| settings.clone())
        .unwrap_or_default()
}

#[tauri::command]
fn update_settings(
    app: AppHandle,
    state: State<'_, SettingsState>,
    settings: Settings,
) -> Result<Settings, String> {
    let existing = state
        .0
        .lock()
        .map_err(|_| "settings state poisoned")?
        .clone();
    let mut next = settings;
    // The local settings page only sends the launch toggles; never let that
    // erase the remembered server origin (which is also the Connector trust
    // root).
    if next.server_url.trim().is_empty() {
        next.server_url = existing.server_url.clone();
    } else if normalize_server_origin(&next.server_url).is_none() {
        return Err("invalid server url".to_string());
    }
    // `last_server_url` is derived from the configured server while one is
    // set; the settings page never supplies it.
    next.last_server_url = normalize_server_origin(&next.server_url)
        .unwrap_or_else(|| existing.last_server_url.clone());
    let server_changed =
        normalize_server_origin(&existing.server_url) != normalize_server_origin(&next.server_url);
    apply_settings(&next)?;
    save_settings(&app, &next)?;
    *state.0.lock().map_err(|_| "settings state poisoned")? = next.clone();
    if server_changed {
        clear_navigation_trust(&app);
        #[cfg(desktop)]
        stop_connector_now(&app);
    }
    Ok(next)
}

#[tauri::command]
async fn open_settings(app: AppHandle) -> Result<(), String> {
    open_settings_window(&app)
}

#[tauri::command]
async fn close_settings(window: tauri::WebviewWindow) -> Result<(), String> {
    window.close().map_err(|error| error.to_string())
}

#[tauri::command]
async fn window_minimize(webview: tauri::Webview) -> Result<(), String> {
    #[cfg(desktop)]
    {
        return webview
            .window()
            .minimize()
            .map_err(|error| error.to_string());
    }
    #[cfg(not(desktop))]
    {
        let _ = webview;
        Err("window controls are only available in the desktop app".to_string())
    }
}

#[tauri::command]
async fn window_toggle_maximize(webview: tauri::Webview) -> Result<(), String> {
    #[cfg(desktop)]
    {
        let window = webview.window();
        let maximized = window.is_maximized().map_err(|error| error.to_string())?;
        return if maximized {
            window.unmaximize().map_err(|error| error.to_string())
        } else {
            window.maximize().map_err(|error| error.to_string())
        };
    }
    #[cfg(not(desktop))]
    {
        let _ = webview;
        Err("window controls are only available in the desktop app".to_string())
    }
}

#[tauri::command]
async fn window_close(webview: tauri::Webview) -> Result<(), String> {
    webview.window().close().map_err(|error| error.to_string())
}

/// Hides the window to the tray. This is what the title-bar close button does;
/// only the explicit "退出" action really terminates the app.
#[tauri::command]
async fn window_hide(webview: tauri::Webview) -> Result<(), String> {
    webview.window().hide().map_err(|error| error.to_string())
}

#[tauri::command]
async fn window_show(webview: tauri::Webview) -> Result<(), String> {
    #[cfg(desktop)]
    {
        let window = webview.window();
        window.show().map_err(|error| error.to_string())?;
        let _ = window.unminimize();
        let _ = window.set_focus();
        return Ok(());
    }
    #[cfg(not(desktop))]
    {
        let _ = webview;
        Err("window controls are only available in the desktop app".to_string())
    }
}

#[tauri::command]
async fn window_state(webview: tauri::Webview) -> Result<serde_json::Value, String> {
    let window = webview.window();
    Ok(serde_json::json!({
        "visible": window.is_visible().unwrap_or(false),
        "minimized": window.is_minimized().unwrap_or(false),
        "maximized": window.is_maximized().unwrap_or(false),
    }))
}

#[tauri::command]
async fn window_is_maximized(webview: tauri::Webview) -> Result<bool, String> {
    webview
        .window()
        .is_maximized()
        .map_err(|error| error.to_string())
}

#[tauri::command]
fn quit_app(app: AppHandle) {
    request_exit(&app);
}

/// Return from the Connect screen to the workspace shown before "Change server".
#[tauri::command]
async fn cancel_server_change(app: AppHandle) -> Result<(), String> {
    #[cfg(not(desktop))]
    {
        let _ = app;
        return Err("server switching is only available in the desktop app".to_string());
    }
    #[cfg(desktop)]
    {
        let previous = {
            let state = app.state::<PreviousServerState>();
            let guard = state
                .0
                .lock()
                .map_err(|_| "server state poisoned".to_string())?;
            guard.clone()
        };
        let target = previous.ok_or_else(|| "没有可以返回的服务器".to_string())?;
        let url = target
            .parse::<tauri::Url>()
            .map_err(|error| format!("invalid workspace URL: {error}"))?;
        // The previous workspace can belong to a different server than the
        // one in settings if the user saved another address; authorize the
        // exact previous origin for this single hand-back.
        if let Ok(mut trusted) = app.state::<NavigationTrustState>().0.lock() {
            *trusted = normalize_server_origin(&target);
        }
        let content =
            content_webview(&app).ok_or_else(|| "content webview unavailable".to_string())?;
        content
            .navigate(url)
            .map_err(|error| format!("navigate back to the workspace: {error}"))?;
        if let Some(window) = app.get_window("main") {
            let _ = window.show();
            let _ = window.set_focus();
        }
        let state = app.state::<PreviousServerState>();
        if let Ok(mut guard) = state.0.lock() {
            *guard = None;
        }
        Ok(())
    }
}

/// Persists the server origin chosen on the local Connect screen. This is the
/// trust root for automatic Connector start/pairing and the content webview's
/// navigation guard, so the value is validated and a changed server stops the
/// currently running Connector immediately. Do not read `webview.url()` here:
/// on Android the Tao event loop runs on the UI thread and `Webview::url()`
/// waits on a main-pipe callback served by that same thread, so it blocks
/// until timeout. Tauri's ACL already rejects custom commands from remote
/// origins, and the local Connect page never takes a server from a query
/// string, so only shell-owned local pages can reach this command.
#[tauri::command]
fn remember_server(
    app: AppHandle,
    state: State<'_, SettingsState>,
    server_url: String,
) -> Result<(), String> {
    let input = server_url.trim();
    if input.is_empty() {
        return Err("invalid server url".to_string());
    }
    let origin = normalize_server_origin(input).ok_or_else(|| "invalid server url".to_string())?;
    let mut settings = state
        .0
        .lock()
        .map_err(|_| "settings state poisoned")?
        .clone();
    let previous = normalize_server_origin(&settings.server_url);
    settings.server_url = input.to_string();
    settings.last_server_url = origin.clone();
    save_settings(&app, &settings)?;
    *state.0.lock().map_err(|_| "settings state poisoned")? = settings;
    clear_navigation_trust(&app);
    if previous.as_deref() != Some(origin.as_str()) {
        #[cfg(desktop)]
        stop_connector_now(&app);
    }
    Ok(())
}

/// The local Connect screen remembers an address the user saved without
/// signing in yet, so its automatic resume may reach that server on the next
/// launch. This only updates the resume grant; it does not configure the
/// Connector server or clear the current navigation trust.
#[tauri::command]
fn remember_resume_server(
    app: AppHandle,
    state: State<'_, SettingsState>,
    server_url: String,
) -> Result<(), String> {
    let origin =
        normalize_server_origin(&server_url).ok_or_else(|| "invalid server url".to_string())?;
    let mut settings = state
        .0
        .lock()
        .map_err(|_| "settings state poisoned")?
        .clone();
    if normalize_server_origin(&settings.last_server_url).as_deref() == Some(origin.as_str()) {
        return Ok(());
    }
    settings.last_server_url = origin;
    save_settings(&app, &settings)?;
    *state.0.lock().map_err(|_| "settings state poisoned")? = settings;
    Ok(())
}

/// Runtime-only navigation grant for the local Connect screen's hand-off.
/// Only a server the shell already knows about is accepted (configured server,
/// remembered resume origin, pairing record, or the workspace it came from
/// before "Change server"). A server supplied in a query string is never in
/// that set; custom commands are additionally local-page-only under Tauri's
/// ACL. This command does not call `webview.url()` (unsafe on Android's UI
/// thread event loop).
#[tauri::command]
fn authorize_navigation(
    app: AppHandle,
    state: State<'_, SettingsState>,
    server_url: String,
) -> Result<(), String> {
    let origin =
        normalize_server_origin(&server_url).ok_or_else(|| "invalid server url".to_string())?;
    let configured = configured_server_origin(&app).unwrap_or_default();
    let resume = state
        .0
        .lock()
        .map(|settings| settings.last_server_url.clone())
        .unwrap_or_default();
    let paired = load_paired_server(&app)
        .and_then(|server| normalize_server_origin(&server))
        .unwrap_or_default();
    let previous = app
        .state::<PreviousServerState>()
        .0
        .lock()
        .ok()
        .and_then(|guard| guard.clone())
        .unwrap_or_default();
    let known = [
        configured.as_str(),
        resume.as_str(),
        paired.as_str(),
        previous.as_str(),
    ];
    if !server_origin_allowed(&origin, &known) {
        return Err(
            "server has not been remembered by the shell; save it on the Connect screen first"
                .to_string(),
        );
    }
    let navigation_trust = app.state::<NavigationTrustState>();
    let mut trusted = navigation_trust
        .0
        .lock()
        .map_err(|_| "navigation trust state poisoned")?;
    *trusted = Some(origin);
    Ok(())
}

/// Signs out of the current server and forgets the local session. The
/// server-side token is revoked with a same-origin `/portal/logout` POST when
/// the main window is still on the server; afterwards all WebView data
/// (cookies + localStorage) is dropped so the next launch starts clean.
#[tauri::command]
async fn logout_account(app: AppHandle, state: State<'_, SettingsState>) -> Result<(), String> {
    let configured = configured_server_origin(&app).unwrap_or_default();
    let authorized = app
        .state::<NavigationTrustState>()
        .0
        .lock()
        .ok()
        .and_then(|trusted| trusted.clone());

    let target: Option<tauri::Webview> = {
        #[cfg(desktop)]
        {
            content_webview(&app)
        }
        #[cfg(not(desktop))]
        {
            None
        }
    };
    let mut logout_origin: Option<String> = None;
    if let Some(webview) = target {
        // The webview may legitimately sit on a previous server that the
        // Connect screen authorized for a hand-back while settings already
        // named a new server. Revoke the session on whichever configured or
        // authorized origin is actually loaded; never POST anywhere else.
        let origin = webview
            .url()
            .ok()
            .and_then(|url| trusted_logout_origin(&configured, authorized.as_deref(), &url));
        if let Some(origin) = origin {
            let action = format!(
                "(function(){{var f=document.createElement('form');f.method='POST';f.action='{origin}/portal/logout';document.body.appendChild(f);f.submit();}})()"
            );
            let _ = webview.eval(&action);
            std::thread::sleep(std::time::Duration::from_millis(900));
            logout_origin = Some(origin);
        }
        let _ = webview.clear_all_browsing_data();
        let _ = webview.navigate(connect_page_url()?);
    }
    if let Some(window) = app.get_window("main") {
        let _ = window.show();
        let _ = window.set_focus();
    }

    let mut settings = state
        .0
        .lock()
        .map_err(|_| "settings state poisoned")?
        .clone();
    // Keep a resume grant for the server the user just signed out of; the
    // Connect screen may still auto-resume its remembered address (the server
    // itself decides whether the session is valid).
    let resume = logout_origin
        .or_else(|| normalize_server_origin(&settings.server_url))
        .or_else(|| normalize_server_origin(&settings.last_server_url))
        .unwrap_or_default();
    settings.server_url.clear();
    settings.last_server_url = resume;
    save_settings(&app, &settings)?;
    *state.0.lock().map_err(|_| "settings state poisoned")? = settings;
    clear_navigation_trust(&app);
    #[cfg(desktop)]
    stop_connector_now(&app);
    Ok(())
}

/// Remembers the server origin the main window ended on so the next launch can
/// re-open it directly. Runs on app exit; only a configured shell may refresh
/// its configured origin, and login/register/portal/API/asset URLs and local
/// app pages are ignored so a signed-out shell never promotes a resume grant or
/// transient page into the configured server.
#[cfg(desktop)]
fn persist_current_server(app: &AppHandle) {
    // Never call Webview::url() on Android: the Tao event loop runs on the UI
    // thread and the wry getter blocks on a MainPipe callback serviced by that
    // same thread until the 10s timeout. Android always starts at the local
    // Connect page and persists trusted origins through remember_server /
    // remember_resume_server instead.
    let url = content_webview(app)
        .and_then(|webview| webview.url().ok())
        .or_else(|| {
            app.get_webview("main")
                .and_then(|webview| webview.url().ok())
        });
    let Some(url) = url else {
        return;
    };
    let state = app.state::<SettingsState>();
    let loaded = state.0.lock().map(|settings| settings.clone());
    let Ok(mut settings) = loaded else {
        return;
    };
    // Apply the Connect-screen URL policy and refuse login/register/portal/
    // non-page routes. An empty `server_url` (signed out) is never populated
    // from the current page, even when that page is a resume-authorized server.
    let Some(origin) = persistable_server_origin(&settings.server_url, &url) else {
        return;
    };
    if settings.server_url == origin && settings.last_server_url == origin {
        return;
    }
    settings.last_server_url = origin.clone();
    settings.server_url = origin;
    let _ = save_settings(app, &settings);
    if let Ok(mut current) = state.0.lock() {
        *current = settings;
    };
}

/// Shared navigation policy for every webview. The desktop content webview is
/// guarded at creation; the Android (and iOS) config-created main webview
/// cannot attach a `WebviewBuilder` handler, so this plugin hook enforces the
/// same origin/local-page rules there as well. It also runs on desktop as a
/// second layer for all windows.
fn navigation_guard_allows(app: &AppHandle, url: &tauri::Url) -> bool {
    let configured = app
        .try_state::<SettingsState>()
        .and_then(|state| {
            state
                .0
                .lock()
                .ok()
                .map(|settings| settings.server_url.clone())
        })
        .unwrap_or_default();
    let authorized = app
        .try_state::<NavigationTrustState>()
        .and_then(|state| state.0.lock().ok().and_then(|trusted| trusted.clone()));
    navigation_allowed(&configured, authorized.as_deref(), url)
}

fn navigation_guard_plugin() -> tauri::plugin::TauriPlugin<tauri::Wry> {
    tauri::plugin::Builder::new("waystation-navigation-guard")
        .on_navigation(|webview, url| {
            let app = webview.app_handle();
            navigation_guard_allows(app, url)
        })
        // Defense in depth for navigations the platform navigation handler
        // never reports (notably Android POST 307/308 redirects, which wry's
        // WebViewClient does not route through shouldOverrideUrlLoading). The
        // page-load Started hook still sees the committed URL; replace a
        // disallowed page with the shell's local page rather than leaving a
        // third-party document running with the remote capability.
        .on_page_load(|webview, payload| {
            if payload.event() != PageLoadEvent::Started {
                return;
            }
            if navigation_guard_allows(webview.app_handle(), payload.url()) {
                return;
            }
            if let Ok(fallback) = connect_page_url() {
                let _ = webview.navigate(fallback);
            }
        })
        .build()
}

#[cfg_attr(mobile, tauri::mobile_entry_point)]
pub fn run() {
    let mut builder = tauri::Builder::default()
        .plugin(tauri_plugin_shell::init())
        .plugin(tauri_plugin_opener::init())
        .plugin(tauri_plugin_notification::init())
        .plugin(tauri_plugin_google_auth::init())
        .plugin(navigation_guard_plugin());
    // Closing the window parks the app in the tray, so a second launch must
    // surface the running instance instead of starting a duplicate.
    #[cfg(desktop)]
    {
        builder = builder.plugin(tauri_plugin_single_instance::init(|app, _args, _cwd| {
            // A second launch surfaces the running instance.
            show_main_window(app);
        }));
    }
    builder
        .manage(ConnectorState::default())
        .manage(ConnectorAttempt::default())
        .manage(SettingsState::default())
        .manage(ExitState::default())
        .manage(PreviousServerState::default())
        .manage(NavigationTrustState::default())
        .invoke_handler(tauri::generate_handler![
            start_connector,
            connector_paired,
            connector_pairing,
            connector_reconnect,
            connector_harnesses,
            connector_status,
            stop_connector,
            get_settings,
            update_settings,
            open_settings,
            close_settings,
            open_connect,
            remember_server,
            remember_resume_server,
            authorize_navigation,
            logout_account,
            window_minimize,
            window_toggle_maximize,
            window_close,
            window_hide,
            window_show,
            open_external,
            window_state,
            window_is_maximized,
            quit_app,
            show_app_menu,
            cancel_server_change
        ])
        .setup(|app| {
            #[cfg(desktop)]
            if let Err(error) = install_app_menu(app) {
                eprintln!("[shell] could not install the app menu: {error}");
            }
            let settings = load_settings(app.handle());
            if let Err(error) = apply_settings(&settings) {
                eprintln!("[settings] could not apply launch entries: {error}");
            }
            let remembered_server = settings.server_url.clone();
            if let Ok(mut current) = app.state::<SettingsState>().0.lock() {
                *current = settings;
            }
            if let Some(window) = app.get_window("main") {
                let _ = window.set_title("Agents Waystation");
                // Automatic login: with a remembered server the content webview
                // opens it directly; the server cookie decides between the
                // workspace and its login page, so the picker is not needed on
                // every launch.
                #[cfg(desktop)]
                if let Err(error) = create_content(app.handle(), &remembered_server) {
                    eprintln!("[shell] could not create content webview: {error}");
                }

                if started_silently() {
                    let _ = window.hide();
                } else {
                    let _ = window.show();
                    let _ = window.set_focus();
                }
            }
            #[cfg(windows)]
            remove_legacy_connector_entry();
            #[cfg(desktop)]
            spawn_connector_monitor(app.handle().clone());
            #[cfg(desktop)]
            if let Err(error) = build_tray(app.handle()) {
                eprintln!("[tray] could not create tray icon: {error}");
            }
            Ok(())
        })
        .build(tauri::generate_context!())
        .expect("error while building Agents Waystation")
        .run(|app_handle, event| {
            if let tauri::RunEvent::Exit = event {
                #[cfg(desktop)]
                {
                    stop_connector_now(app_handle);
                    persist_current_server(app_handle);
                }
                #[cfg(not(desktop))]
                {
                    let _ = app_handle;
                }
            }
        });
}

#[cfg(test)]
mod tests {
    use super::*;

    fn settings(server_url: &str, last_server_url: &str) -> Settings {
        Settings {
            server_url: server_url.to_string(),
            last_server_url: last_server_url.to_string(),
            ..Settings::default()
        }
    }

    #[test]
    fn legacy_lan_http_server_is_dropped_on_load() {
        let mut loaded = settings("http://192.168.1.20:8080", "");
        assert!(sanitize_settings(&mut loaded));
        assert_eq!(loaded.server_url, "");
        assert_eq!(loaded.last_server_url, "");

        let mut split = settings("http://192.168.1.20:8080", "https://old.example");
        assert!(sanitize_settings(&mut split));
        assert_eq!(split.server_url, "");
        assert_eq!(split.last_server_url, "https://old.example");
    }

    #[test]
    fn loopback_http_and_https_servers_survive_sanitizing() {
        let mut loopback = settings("http://127.0.0.1:8080", "");
        assert!(sanitize_settings(&mut loopback));
        assert_eq!(loopback.server_url, "http://127.0.0.1:8080");
        assert_eq!(loopback.last_server_url, "http://127.0.0.1:8080");

        let mut https = settings("https://aw.example/base", "");
        assert!(sanitize_settings(&mut https));
        assert_eq!(https.server_url, "https://aw.example/base");
        assert_eq!(https.last_server_url, "https://aw.example");
    }

    #[test]
    fn sanitize_keeps_a_valid_resume_origin_after_sign_out() {
        let mut signed_out = settings("", "https://saved.example/path");
        assert!(sanitize_settings(&mut signed_out));
        assert_eq!(signed_out.server_url, "");
        assert_eq!(signed_out.last_server_url, "https://saved.example");

        let mut clean = settings("https://aw.example", "https://aw.example");
        assert!(!sanitize_settings(&mut clean));
    }

    #[test]
    fn sanitize_clears_invalid_resume_origins() {
        let mut loaded = settings("", "http://192.168.1.20:8080");
        assert!(sanitize_settings(&mut loaded));
        assert_eq!(loaded.last_server_url, "");
    }

    #[cfg(desktop)]
    #[test]
    fn monitor_retry_backoff_doubles_and_is_capped() {
        use std::time::Duration;

        assert_eq!(
            next_monitor_retry_delay(Duration::from_secs(12)),
            Duration::from_secs(24)
        );
        assert_eq!(
            next_monitor_retry_delay(Duration::from_secs(48)),
            Duration::from_secs(96)
        );
        assert_eq!(
            next_monitor_retry_delay(Duration::from_secs(96)),
            Duration::from_secs(120)
        );
        assert_eq!(
            next_monitor_retry_delay(Duration::from_secs(120)),
            Duration::from_secs(120)
        );
    }

    #[test]
    fn connector_start_attempts_are_serialized() {
        let flag = Arc::new(AtomicBool::new(false));
        let first = begin_connector_attempt(&flag).expect("first attempt starts");
        assert!(begin_connector_attempt(&flag).is_none());
        // While held, the monitor skips and the manual reconnect reports a
        // transient error; neither can start a second pairing/spawn.
        assert_eq!(connector_attempt_contention(false), Ok(()));
        assert!(connector_attempt_contention(true).is_err());
        drop(first);
        let second = begin_connector_attempt(&flag).expect("attempt can start after release");
        assert!(flag.load(Ordering::SeqCst));
        assert!(begin_connector_attempt(&flag).is_none());
        drop(second);
        assert!(!flag.load(Ordering::SeqCst));
        // Dropping a failed/early-return guard must release the slot promptly.
        {
            let _early_return = begin_connector_attempt(&flag).expect("slot released");
        }
        assert!(begin_connector_attempt(&flag).is_some());
    }
}
