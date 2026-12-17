use serde::{Deserialize, Serialize};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use tauri::{
    AppHandle, LogicalPosition, LogicalSize, Manager, State, WebviewBuilder, WebviewUrl,
    WebviewWindowBuilder, WindowEvent,
};
use tauri_plugin_shell::process::CommandChild;
use tauri_plugin_shell::ShellExt;
use tauri_plugin_opener::OpenerExt;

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
}

impl Default for Settings {
    fn default() -> Self {
        Self {
            auto_start: false,
            silent_start: false,
            server_url: String::new(),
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
        let guard = state.0.lock().map_err(|_| "app menu state poisoned".to_string())?;
        let menu = guard.as_ref().ok_or_else(|| "app menu unavailable".to_string())?;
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
    std::fs::read_to_string(path)
        .ok()
        .and_then(|raw| serde_json::from_str(&raw).ok())
        .unwrap_or_default()
}

fn save_settings(app: &AppHandle, settings: &Settings) -> Result<(), String> {
    let path = settings_path(app)?;
    if let Some(dir) = path.parent() {
        std::fs::create_dir_all(dir).map_err(|error| format!("create settings dir: {error}"))?;
    }
    let raw = serde_json::to_string_pretty(settings)
        .map_err(|error| format!("encode settings: {error}"))?;
    std::fs::write(&path, raw).map_err(|error| format!("write settings: {error}"))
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
    window
        .add_child(
            WebviewBuilder::new("content", url),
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
    #[cfg(any(windows, target_os = "android", target_os = "ios"))]
    const ORIGIN: &str = "http://tauri.localhost";
    #[cfg(not(any(windows, target_os = "android", target_os = "ios")))]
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
            if matches!(url.scheme(), "http" | "https")
                && url.host_str() != Some("tauri.localhost")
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
    start_connector_impl(app, state.0.clone(), server_url, pair_code).await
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

/// Reports whether this machine already holds a Connector pairing, so the
/// settings panel can explain a failed auto-start as "未配对" instead of a raw
/// exit code.
#[tauri::command]
fn connector_paired() -> bool {
    let Some(path) = connector_state_path() else {
        return false;
    };
    let Ok(raw) = std::fs::read_to_string(path) else {
        return false;
    };
    let Ok(value) = serde_json::from_str::<serde_json::Value>(&raw) else {
        return false;
    };
    value
        .get("token")
        .and_then(|token| token.as_str())
        .map(|token| !token.trim().is_empty())
        .unwrap_or(false)
}

#[cfg(desktop)]
fn content_server(app: &AppHandle) -> Option<String> {
    let webview = app.get_webview("content")?;
    let url = webview.url().ok()?;
    if url.scheme() != "http" && url.scheme() != "https" {
        return None;
    }
    let host = url.host_str()?;
    if host == "tauri.localhost" {
        return None;
    }
    let path = url.path();
    if path.starts_with("/login") || path.starts_with("/register") || path.starts_with("/portal") {
        return None;
    }
    Some(match url.port() {
        Some(port) => format!("{}://{}:{}", url.scheme(), host, port),
        None => format!("{}://{}", url.scheme(), host),
    })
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
    let url = format!("{}/api/v1/devices/pairing-code", server.trim_end_matches('/'));
    let response = ureq::post(&url)
        .set("Cookie", cookie)
        .call()
        .map_err(|error| match error {
            ureq::Error::Status(code, response) => {
                format!("pairing code request failed: HTTP {code} {}", response.status_text())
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
async fn ensure_connector_running(app: &AppHandle, server: &str) -> Result<(), String> {
    let shared = app.state::<ConnectorState>().0.clone();
    {
        let connector = shared.lock().map_err(|_| STATE_POISONED)?;
        if matches!(
            connector.status.status,
            ConnectorPhase::Running | ConnectorPhase::Starting
        ) {
            return Ok(());
        }
    }
    let mut pair_code = String::new();
    if !connector_paired() {
        let cookie = cookie_header_for(app, server)
            .ok_or_else(|| "no login cookie for the server".to_string())?;
        pair_code = create_pairing_code(server, &cookie)?;
    }
    start_connector_impl(app.clone(), shared, server.to_string(), pair_code).await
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

/// The Connector is only allowed to run while the app process is alive and the
/// content webview sits on the logged-in workspace. A background thread watches
/// that state, starts the Connector (pairing it on first use) and stops it on
/// sign-out. Closing the window to the tray keeps the process (and therefore the
/// Connector) running.
#[cfg(desktop)]
fn spawn_connector_monitor(app: AppHandle) {
    std::thread::spawn(move || {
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
                    if matches!(phase, ConnectorPhase::Stopped | ConnectorPhase::Error)
                        && last_attempt.elapsed() > std::time::Duration::from_secs(12)
                    {
                        last_attempt = std::time::Instant::now();
                        if let Err(error) =
                            tauri::async_runtime::block_on(ensure_connector_running(&app, &server))
                        {
                            eprintln!("[connector] monitor: {error}");
                        }
                    }
                }
                None => {
                    if matches!(
                        phase,
                        ConnectorPhase::Running | ConnectorPhase::Starting
                    ) {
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
        stop_connector_now(&app);
        let server =
            content_server(&app).ok_or_else(|| "not logged in".to_string())?;
        return ensure_connector_running(&app, &server).await;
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
    serde_json::from_slice(&output.stdout)
        .map_err(|error| format!("parse harness list: {error}"))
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
    apply_settings(&settings)?;
    save_settings(&app, &settings)?;
    *state.0.lock().map_err(|_| "settings state poisoned")? = settings.clone();
    Ok(settings)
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
            let guard = state.0.lock().map_err(|_| "server state poisoned".to_string())?;
            guard.clone()
        };
        let target = previous.ok_or_else(|| "没有可以返回的服务器".to_string())?;
        let url = target
            .parse::<tauri::Url>()
            .map_err(|error| format!("invalid workspace URL: {error}"))?;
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

#[tauri::command]
fn remember_server(
    app: AppHandle,
    state: State<'_, SettingsState>,
    server_url: String,
) -> Result<(), String> {
    let mut settings = state
        .0
        .lock()
        .map_err(|_| "settings state poisoned")?
        .clone();
    settings.server_url = server_url.trim().to_string();
    save_settings(&app, &settings)?;
    *state.0.lock().map_err(|_| "settings state poisoned")? = settings;
    Ok(())
}

/// Signs out of the current server and forgets the local session. The
/// server-side token is revoked with a same-origin `/portal/logout` POST when
/// the main window is still on the server; afterwards all WebView data
/// (cookies + localStorage) is dropped so the next launch starts clean.
#[tauri::command]
async fn logout_account(app: AppHandle, state: State<'_, SettingsState>) -> Result<(), String> {
    let server_url = state
        .0
        .lock()
        .map(|settings| settings.server_url.clone())
        .unwrap_or_default();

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
    if let Some(webview) = target {
        let on_server = match (webview.url(), server_url.parse::<tauri::Url>()) {
            (Ok(current), Ok(server)) => {
                current.scheme() == server.scheme()
                    && current.host_str() == server.host_str()
                    && current.port_or_known_default() == server.port_or_known_default()
            }
            _ => false,
        };
        if on_server {
            let action = format!(
                "(function(){{var f=document.createElement('form');f.method='POST';f.action='{}/portal/logout';document.body.appendChild(f);f.submit();}})()",
                server_url.trim_end_matches('/')
            );
            let _ = webview.eval(&action);
            std::thread::sleep(std::time::Duration::from_millis(900));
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
    settings.server_url.clear();
    save_settings(&app, &settings)?;
    *state.0.lock().map_err(|_| "settings state poisoned")? = settings;
    Ok(())
}

/// Remembers the server origin the main window ended on so the next launch can
/// re-open it directly. Runs on app exit; the connect page (app origin) and a
/// signed-out state are ignored.
fn persist_current_server(app: &AppHandle) {
    #[cfg(desktop)]
    let url = content_webview(app).and_then(|webview| webview.url().ok());
    #[cfg(not(desktop))]
    let url: Option<tauri::Url> = None;
    let url = match url {
        Some(url) => url,
        None => match app.get_webview("main").and_then(|webview| webview.url().ok()) {
            Some(url) => url,
            None => return,
        },
    };
    if url.scheme() != "http" && url.scheme() != "https" {
        return;
    }
    if url.scheme() != "http" && url.scheme() != "https" {
        return;
    }
    let Some(host) = url.host_str() else {
        return;
    };
    if host == "tauri.localhost" {
        return;
    }
    let origin = match url.port() {
        Some(port) => format!("{}://{}:{}", url.scheme(), host, port),
        None => format!("{}://{}", url.scheme(), host),
    };
    let state = app.state::<SettingsState>();
    let loaded = state.0.lock().map(|settings| settings.clone());
    let Ok(mut settings) = loaded else {
        return;
    };
    if settings.server_url == origin {
        return;
    }
    settings.server_url = origin;
    let _ = save_settings(app, &settings);
    if let Ok(mut current) = state.0.lock() {
        *current = settings;
    };
}

#[cfg_attr(mobile, tauri::mobile_entry_point)]
pub fn run() {
    let mut builder = tauri::Builder::default()
        .plugin(tauri_plugin_shell::init())
        .plugin(tauri_plugin_opener::init())
        .plugin(tauri_plugin_notification::init())
        .plugin(tauri_plugin_google_auth::init());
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
        .manage(SettingsState::default())
        .manage(ExitState::default())
        .manage(PreviousServerState::default())
        .invoke_handler(tauri::generate_handler![
            start_connector,
            connector_paired,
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
                stop_connector_now(app_handle);
                persist_current_server(app_handle);
            }
        });
}
