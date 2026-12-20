//! Pure origin/trust helpers shared by the desktop shell.
//!
//! The remote waystation web client runs inside the privileged `content`
//! webview. Nothing in this module touches Tauri runtime state so every rule
//! can be unit-tested without launching an app; the shell feeds it the
//! user-configured server URL, the content webview URL and the persisted
//! connector pairing.

use tauri::Url;

const LOGIN_PATH_PREFIXES: [&str; 3] = ["/login", "/register", "/portal"];

/// True for the host spellings the shell accepts as a local loopback server
/// over plain HTTP. Mirrors the shared Connect screen and the Android network
/// security config: only `localhost` and `127.0.0.1`; LAN/public hosts require
/// HTTPS.
pub(crate) fn is_loopback_host(host: &str) -> bool {
    let host = host.trim_start_matches('[').trim_end_matches(']');
    host.eq_ignore_ascii_case("localhost") || host == "127.0.0.1"
}

/// Returns the canonical `scheme://host[:port]` origin for http(s) URLs.
pub(crate) fn origin_of(url: &Url) -> Option<String> {
    if url.scheme() != "http" && url.scheme() != "https" {
        return None;
    }
    url.host_str()?;
    Some(url.origin().ascii_serialization())
}

/// Normalizes a user-supplied server address to the origin the shell is willing
/// to trust. Only plain http(s) URLs without embedded credentials are accepted;
/// the bundled `tauri.localhost` app origin is never a valid server. Plain
/// `http://` is limited to loopback hosts so a legacy LAN address cannot be
/// loaded as cleartext after the Connect screen started enforcing HTTPS.
pub(crate) fn normalize_server_origin(raw: &str) -> Option<String> {
    let raw = raw.trim();
    if raw.is_empty() {
        return None;
    }
    let url = Url::parse(raw).ok()?;
    if url.scheme() != "http" && url.scheme() != "https" {
        return None;
    }
    if !url.username().is_empty() || url.password().is_some() {
        return None;
    }
    let host = url.host_str()?;
    if host.eq_ignore_ascii_case("tauri.localhost") {
        return None;
    }
    if url.scheme() == "http" && !is_loopback_host(host) {
        return None;
    }
    origin_of(&url)
}

/// Returns `Some(origin)` only when the content webview sits on exactly the
/// origin of the user-configured server.
pub(crate) fn trusted_content_origin(configured_server: &str, content_url: &Url) -> Option<String> {
    let configured = normalize_server_origin(configured_server)?;
    let content = origin_of(content_url)?;
    (content == configured).then_some(configured)
}

/// The shell's own bundled pages (`connect.html`, `settings.html`,
/// `shell.html`) plus harmless blank documents.
pub(crate) fn is_local_app_url(url: &Url) -> bool {
    match url.scheme() {
        "tauri" => url.host_str() == Some("localhost") || url.host_str().is_none(),
        "about" => url.as_str() == "about:blank",
        "http" | "https" => url
            .host_str()
            .is_some_and(|host| host.eq_ignore_ascii_case("tauri.localhost")),
        _ => false,
    }
}

/// True for the server's login/registration/portal routes. The monitor stops
/// the Connector while the content view is on these paths.
pub(crate) fn is_login_path(url: &Url) -> bool {
    let path = url.path();
    LOGIN_PATH_PREFIXES
        .iter()
        .any(|prefix| path.starts_with(prefix))
}

/// Navigation guard for the content webview: http(s) targets must stay on the
/// configured server or on an origin the local Connect screen explicitly
/// authorized for the current hand-off. Bundled local pages and `about:blank`
/// remain reachable. External schemes (`mailto:`, custom schemes, ...) are
/// never allowed as top-level webview navigations.
pub(crate) fn navigation_allowed(
    configured_server: &str,
    authorized_server: Option<&str>,
    target_url: &Url,
) -> bool {
    if is_local_app_url(target_url) {
        return true;
    }
    let Some(target_origin) = origin_of(target_url) else {
        return false;
    };
    if normalize_server_origin(configured_server).as_deref() == Some(target_origin.as_str()) {
        return true;
    }
    authorized_server
        .and_then(normalize_server_origin)
        .as_deref()
        == Some(target_origin.as_str())
}

/// Origin to send a server-side logout POST to. Only the configured server or
/// an origin the local Connect screen authorized for the current hand-off is
/// accepted; local pages and arbitrary origins yield `None`.
pub(crate) fn trusted_logout_origin(
    configured_server: &str,
    authorized_server: Option<&str>,
    content_url: &Url,
) -> Option<String> {
    let content = origin_of(content_url)?;
    if normalize_server_origin(configured_server).as_deref() == Some(content.as_str()) {
        return Some(content);
    }
    if authorized_server
        .and_then(normalize_server_origin)
        .as_deref()
        == Some(content.as_str())
    {
        return Some(content);
    }
    None
}

/// Origin to persist as the configured server on desktop exit.
///
/// A signed-out shell (`configured_server` empty) must not promote a resume
/// grant or a transient page URL into the configured trust root. Login,
/// registration, portal and non-page routes are also never persisted; only a
/// real http(s) server page while a server is already configured is eligible.
pub(crate) fn persistable_server_origin(
    configured_server: &str,
    content_url: &Url,
) -> Option<String> {
    normalize_server_origin(configured_server)?;
    if is_login_path(content_url) {
        return None;
    }
    let path = content_url.path();
    const NON_PAGE_PREFIXES: [&str; 5] = ["/api/", "/auth/", "/assets/", "/plugins/", "/shell/"];
    const NON_PAGE_PATHS: [&str; 3] = ["/sw.js", "/favicon.ico", "/icon.png"];
    if NON_PAGE_PREFIXES
        .iter()
        .any(|prefix| path.starts_with(*prefix))
        || NON_PAGE_PATHS.contains(&path)
    {
        return None;
    }
    normalize_server_origin(content_url.as_str())
}

/// True when `requested` is one of the server origins the shell already knows
/// about. Used by `authorize_navigation` so the local Connect page can only
/// grant a hand-off to a server the shell remembered, never an arbitrary URL
/// supplied in a query string.
pub(crate) fn server_origin_allowed(requested: &str, known: &[&str]) -> bool {
    let Some(requested) = normalize_server_origin(requested) else {
        return false;
    };
    known
        .iter()
        .any(|candidate| normalize_server_origin(candidate).as_deref() == Some(requested.as_str()))
}

/// True when the persisted connector pairing belongs to the given server.
/// Missing/unparseable pairing records never match.
pub(crate) fn pairing_matches_server(paired_server: Option<&str>, configured_server: &str) -> bool {
    let Some(configured) = normalize_server_origin(configured_server) else {
        return false;
    };
    let Some(paired) = paired_server.and_then(normalize_server_origin) else {
        return false;
    };
    paired == configured
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum ConnectorStartMode {
    /// Start with the already persisted connector token.
    Token,
    /// Mint a fresh pairing code through the logged-in server session.
    Pair,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum ConnectorBlockReason {
    NoConfiguredServer,
    ContentOriginNotTrusted,
    PairingNeedsExplicitRepair,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum ConnectorStartDecision {
    Start(ConnectorStartMode),
    Blocked(ConnectorBlockReason),
}

/// Provenance read from the Connector's `state.json`: whether a token exists
/// and which server that token was issued by (`serverUrl`). A missing or
/// unparseable `serverUrl` leaves `server` unknown, which never matches a
/// configured server.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub(crate) struct ConnectorTokenState {
    pub(crate) token_present: bool,
    pub(crate) server: Option<String>,
}

/// Parses the token provenance out of the Connector state file. Kept pure so
/// the trust rules can be tested without a filesystem or Tauri runtime.
pub(crate) fn parse_connector_state(raw: &str) -> ConnectorTokenState {
    let Ok(value) = serde_json::from_str::<serde_json::Value>(raw) else {
        return ConnectorTokenState::default();
    };
    let token_present = value
        .get("token")
        .and_then(|token| token.as_str())
        .map(|token| !token.trim().is_empty())
        .unwrap_or(false);
    let server = value
        .get("serverUrl")
        .and_then(|server| server.as_str())
        .map(str::trim)
        .filter(|server| !server.is_empty())
        .and_then(normalize_server_origin);
    ConnectorTokenState {
        token_present,
        server,
    }
}

/// Central auto-start / auto-pair policy.
///
/// * The content webview must be on the configured server origin.
/// * A stored connector token is reused only when the token's own persisted
///   `serverUrl` AND the shell's pairing record both name the configured origin.
/// * The automatic monitor may create a pairing code only for a first pairing
///   (no token and no prior pairing record) or while retrying a pairing attempt
///   recorded for the same server without a token. Once a token exists for
///   another (or unknown) server, or a token/record belongs to another server,
///   only an explicit user action may pair again.
pub(crate) fn decide_connector_start(
    configured_server: &str,
    content_url: &Url,
    has_token: bool,
    token_server: Option<&str>,
    paired_server: Option<&str>,
    explicit: bool,
) -> ConnectorStartDecision {
    let Some(configured) = normalize_server_origin(configured_server) else {
        return ConnectorStartDecision::Blocked(ConnectorBlockReason::NoConfiguredServer);
    };
    if trusted_content_origin(&configured, content_url).is_none() {
        return ConnectorStartDecision::Blocked(ConnectorBlockReason::ContentOriginNotTrusted);
    }
    let paired_present = paired_server
        .map(str::trim)
        .filter(|value| !value.is_empty());
    let pairing_matches = pairing_matches_server(paired_present, &configured);
    let token_matches = has_token && pairing_matches_server(token_server, &configured);
    if token_matches && pairing_matches {
        return ConnectorStartDecision::Start(ConnectorStartMode::Token);
    }
    if explicit {
        return ConnectorStartDecision::Start(ConnectorStartMode::Pair);
    }
    if has_token {
        // A token exists, but it was not proven to belong to this server (for
        // example the token for server A is still on disk after a failed pair
        // to server B). Never reuse it automatically; only an explicit
        // reconnect may replace it.
        return ConnectorStartDecision::Blocked(ConnectorBlockReason::PairingNeedsExplicitRepair);
    }
    match paired_present {
        // Fresh machine: nothing paired yet, and the content view is on the
        // configured server, so the first automatic pairing is allowed.
        None => ConnectorStartDecision::Start(ConnectorStartMode::Pair),
        // A previous automatic pairing attempt for this same server did not
        // leave a token; let the monitor retry it.
        Some(_) if pairing_matches => ConnectorStartDecision::Start(ConnectorStartMode::Pair),
        // A pairing record for another server blocks silent re-pairing.
        _ => ConnectorStartDecision::Blocked(ConnectorBlockReason::PairingNeedsExplicitRepair),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn url(raw: &str) -> Url {
        Url::parse(raw).expect("valid test url")
    }

    #[test]
    fn origin_of_only_accepts_http_and_https() {
        assert_eq!(
            origin_of(&url("https://aw.example:8443/workspace?x=1")).as_deref(),
            Some("https://aw.example:8443")
        );
        assert_eq!(
            origin_of(&url("http://127.0.0.1:8080/login")).as_deref(),
            Some("http://127.0.0.1:8080")
        );
        assert_eq!(origin_of(&url("tauri://localhost/connect.html")), None);
        assert_eq!(origin_of(&url("file:///tmp/index.html")), None);
    }

    #[test]
    fn normalize_server_origin_strips_paths_and_rejects_unsafe_forms() {
        assert_eq!(
            normalize_server_origin("  https://Aw.Example:443/base/  ").as_deref(),
            Some("https://aw.example")
        );
        assert_eq!(
            normalize_server_origin("http://localhost:8080/").as_deref(),
            Some("http://localhost:8080")
        );
        assert_eq!(normalize_server_origin(""), None);
        assert_eq!(normalize_server_origin("ftp://aw.example"), None);
        assert_eq!(normalize_server_origin("http://tauri.localhost"), None);
        assert_eq!(
            normalize_server_origin("https://user:pass@aw.example"),
            None
        );
    }

    #[test]
    fn plain_http_is_limited_to_loopback_hosts() {
        // Mirrors the shared Connect screen and the Android network security
        // config: loopback over http, everything else over https.
        assert_eq!(
            normalize_server_origin("http://localhost:8080").as_deref(),
            Some("http://localhost:8080")
        );
        assert_eq!(
            normalize_server_origin("http://127.0.0.1:8080").as_deref(),
            Some("http://127.0.0.1:8080")
        );
        assert_eq!(
            normalize_server_origin("http://LOCALHOST:9000/").as_deref(),
            Some("http://localhost:9000")
        );
        assert_eq!(normalize_server_origin("http://10.0.0.5:8080"), None);
        assert_eq!(normalize_server_origin("http://192.168.1.20:8080"), None);
        assert_eq!(normalize_server_origin("http://aw.example"), None);
        assert_eq!(normalize_server_origin("http://[::1]:8080"), None);
        assert_eq!(
            normalize_server_origin("http://127.0.0.1.evil.example"),
            None
        );
        assert_eq!(
            normalize_server_origin("https://aw.example:8443/").as_deref(),
            Some("https://aw.example:8443")
        );
        // A loopback hostname must not smuggle a userinfo or lookalike host.
        assert_eq!(
            normalize_server_origin("http://localhost@evil.example"),
            None
        );
        assert_eq!(
            normalize_server_origin("http://localhost.evil.example"),
            None
        );
    }

    #[test]
    fn trusted_content_origin_requires_exact_origin_match() {
        let configured = "https://aw.example/base";
        assert_eq!(
            trusted_content_origin(configured, &url("https://aw.example/workspace")).as_deref(),
            Some("https://aw.example")
        );
        assert_eq!(
            trusted_content_origin(configured, &url("https://aw.example:444/workspace")),
            None
        );
        assert_eq!(
            trusted_content_origin(configured, &url("https://evil.example/workspace")),
            None
        );
        assert_eq!(
            trusted_content_origin(configured, &url("http://aw.example/workspace")),
            None
        );
        assert_eq!(
            trusted_content_origin("", &url("https://aw.example/workspace")),
            None
        );
        // Legacy cleartext LAN settings are no longer a trusted server.
        assert_eq!(
            trusted_content_origin(
                "http://192.168.1.20:8080",
                &url("http://192.168.1.20:8080/workspace")
            ),
            None
        );
        assert_eq!(
            trusted_content_origin(
                "http://127.0.0.1:8080",
                &url("http://127.0.0.1:8080/workspace")
            )
            .as_deref(),
            Some("http://127.0.0.1:8080")
        );
    }

    #[test]
    fn navigation_guard_keeps_remote_content_on_the_configured_origin() {
        let configured = "https://aw.example";
        assert!(navigation_allowed(
            configured,
            None,
            &url("https://aw.example/s/123")
        ));
        assert!(navigation_allowed(
            configured,
            None,
            &url("https://aw.example/api/v1/auth/google/start")
        ));
        assert!(!navigation_allowed(
            configured,
            None,
            &url("https://evil.example/phish")
        ));
        assert!(!navigation_allowed(
            configured,
            None,
            &url("http://aw.example/downgrade")
        ));
        assert!(!navigation_allowed(
            configured,
            None,
            &url("https://aw.example.evil.test/")
        ));
        assert!(!navigation_allowed(
            configured,
            None,
            &url("file:///etc/passwd")
        ));
    }

    #[test]
    fn navigation_guard_allows_local_pages_and_authorized_handoff() {
        let configured = "https://aw.example";
        assert!(navigation_allowed(
            configured,
            None,
            &url("http://tauri.localhost/connect.html?resume=failed")
        ));
        assert!(navigation_allowed(
            configured,
            None,
            &url("tauri://localhost/connect.html")
        ));
        assert!(navigation_allowed(configured, None, &url("about:blank")));
        // Sign-out clears the configured server; the local Connect screen
        // authorizes the saved server for its automatic resume. The grant is
        // scoped to that exact origin and replaced/cleared by the shell.
        assert!(navigation_allowed(
            "",
            Some("https://saved.example"),
            &url("https://saved.example/login?next=/")
        ));
        assert!(!navigation_allowed(
            "",
            Some("https://saved.example"),
            &url("https://other.example/login")
        ));
        assert!(!navigation_allowed(
            "https://aw.example",
            Some("https://saved.example"),
            &url("https://other.example/login")
        ));
        // Neither a configured nor an authorized cleartext LAN origin is
        // reachable; the navigation guard and the trust policy agree.
        assert!(!navigation_allowed(
            "http://192.168.1.20:8080",
            None,
            &url("http://192.168.1.20:8080/workspace")
        ));
        assert!(!navigation_allowed(
            "",
            Some("http://192.168.1.20:8080"),
            &url("http://192.168.1.20:8080/workspace")
        ));
        assert!(navigation_allowed(
            "http://127.0.0.1:8080",
            None,
            &url("http://127.0.0.1:8080/workspace")
        ));
    }

    #[test]
    fn authorize_origin_must_be_a_known_shell_server() {
        let known = [
            "https://configured.example",
            "https://resume.example",
            "https://paired.example",
        ];
        assert!(server_origin_allowed("https://configured.example", &known));
        assert!(server_origin_allowed("https://resume.example/base", &known));
        assert!(server_origin_allowed("HTTPS://PAIRED.EXAMPLE", &known));
        assert!(!server_origin_allowed("https://evil.example", &known));
        // Cleartext LAN is rejected even if a stale record listed it.
        assert!(!server_origin_allowed(
            "http://192.168.1.20:8080",
            &["http://192.168.1.20:8080"]
        ));
        assert!(!server_origin_allowed(
            "http://[::1]:8080",
            &["http://[::1]:8080"]
        ));
    }

    #[test]
    fn logout_only_targets_the_configured_or_authorized_origin() {
        let content = url("https://previous.example/workspace");
        assert_eq!(
            trusted_logout_origin("https://configured.example", None, &content),
            None
        );
        assert_eq!(
            trusted_logout_origin(
                "https://configured.example",
                Some("https://previous.example"),
                &content
            )
            .as_deref(),
            Some("https://previous.example")
        );
        assert_eq!(
            trusted_logout_origin("https://previous.example", None, &content).as_deref(),
            Some("https://previous.example")
        );
        // Local pages and unrelated origins never receive a logout POST.
        assert_eq!(
            trusted_logout_origin(
                "https://configured.example",
                Some("https://previous.example"),
                &url("http://tauri.localhost/connect.html")
            ),
            None
        );
        assert_eq!(
            trusted_logout_origin(
                "https://configured.example",
                Some("https://previous.example"),
                &url("https://evil.example/")
            ),
            None
        );
    }

    #[test]
    fn exit_persistence_skips_signed_out_and_login_routes() {
        // Signed-out shell: must not promote the resume server into configured.
        assert_eq!(
            persistable_server_origin("", &url("https://saved.example/workspace")),
            None
        );
        // Login/registration/portal routes are never persisted, with or without
        // query parameters.
        let configured = "https://aw.example";
        for target in [
            "https://aw.example/login",
            "https://aw.example/login?next=/&origin=http://tauri.localhost",
            "https://aw.example/register?code=abc",
            "https://aw.example/portal",
            "https://aw.example/portal/login?next=/",
        ] {
            assert_eq!(
                persistable_server_origin(configured, &url(target)),
                None,
                "{target}"
            );
        }
        // Non-page and non-http(s) URLs are ignored.
        for target in [
            "https://aw.example/api/v1/meta",
            "https://aw.example/auth/app/boot?code=abc",
            "https://aw.example/assets/app.js",
            "https://aw.example/sw.js",
            "http://tauri.localhost/connect.html",
            "tauri://localhost/connect.html",
            "about:blank",
        ] {
            assert_eq!(
                persistable_server_origin(configured, &url(target)),
                None,
                "{target}"
            );
        }
        // Real workspace/server pages refresh the origin only while configured.
        assert_eq!(
            persistable_server_origin(configured, &url("https://aw.example/s/session-1"))
                .as_deref(),
            Some("https://aw.example")
        );
        assert_eq!(
            persistable_server_origin(configured, &url("https://aw.example/")).as_deref(),
            Some("https://aw.example")
        );
        assert_eq!(
            persistable_server_origin(
                "https://aw.example",
                &url("https://previous.example/s/session-2")
            )
            .as_deref(),
            Some("https://previous.example")
        );
        // Legacy LAN cleartext is still rejected by the URL policy.
        assert_eq!(
            persistable_server_origin(
                "https://aw.example",
                &url("http://192.168.1.20:8080/s/session-1")
            ),
            None
        );
    }

    #[test]
    fn connector_state_provenance_is_parsed_and_never_defaults_to_a_server() {
        let paired = parse_connector_state(
            r#"{"deviceId":"d","serverUrl":"https://aw.example/base/","token":"secret"}"#,
        );
        assert_eq!(
            paired,
            ConnectorTokenState {
                token_present: true,
                server: Some("https://aw.example".to_string()),
            }
        );
        let unpaired = parse_connector_state(r#"{"serverUrl":"https://aw.example"}"#);
        assert_eq!(
            unpaired,
            ConnectorTokenState {
                token_present: false,
                server: Some("https://aw.example".to_string()),
            }
        );
        // Missing/invalid serverUrl leaves the token's owner unknown.
        let missing = parse_connector_state(r#"{"token":"secret"}"#);
        assert_eq!(
            missing,
            ConnectorTokenState {
                token_present: true,
                server: None,
            }
        );
        let legacy_http =
            parse_connector_state(r#"{"serverUrl":"http://192.168.1.20:8080","token":"secret"}"#);
        assert_eq!(legacy_http.server, None);
        let malformed = parse_connector_state("not json");
        assert_eq!(malformed, ConnectorTokenState::default());
    }

    #[test]
    fn pairing_match_requires_same_origin() {
        assert!(pairing_matches_server(
            Some("https://aw.example/base"),
            "https://AW.example:443"
        ));
        assert!(pairing_matches_server(
            Some("http://127.0.0.1:8080"),
            "http://127.0.0.1:8080"
        ));
        assert!(!pairing_matches_server(
            Some("https://old.example"),
            "https://new.example"
        ));
        assert!(!pairing_matches_server(None, "https://aw.example"));
        assert!(!pairing_matches_server(Some(""), "https://aw.example"));
        assert!(!pairing_matches_server(
            Some("not a url"),
            "https://aw.example"
        ));
        assert!(!pairing_matches_server(Some("https://aw.example"), ""));
    }

    #[test]
    fn fresh_machine_auto_pairs_only_on_configured_origin() {
        let configured = "https://aw.example";
        let content = url("https://aw.example/workspace");
        assert_eq!(
            decide_connector_start(configured, &content, false, None, None, false),
            ConnectorStartDecision::Start(ConnectorStartMode::Pair)
        );
        assert_eq!(
            decide_connector_start(
                configured,
                &url("https://evil.example/workspace"),
                false,
                None,
                None,
                false
            ),
            ConnectorStartDecision::Blocked(ConnectorBlockReason::ContentOriginNotTrusted)
        );
    }

    #[test]
    fn matching_token_reuses_pairing_without_minting_a_code() {
        assert_eq!(
            decide_connector_start(
                "https://aw.example",
                &url("https://aw.example/workspace"),
                true,
                Some("https://aw.example"),
                Some("https://aw.example"),
                false
            ),
            ConnectorStartDecision::Start(ConnectorStartMode::Token)
        );
        // Same result for explicit reconnect.
        assert_eq!(
            decide_connector_start(
                "https://aw.example",
                &url("https://aw.example/workspace"),
                true,
                Some("https://aw.example"),
                Some("https://aw.example"),
                true
            ),
            ConnectorStartDecision::Start(ConnectorStartMode::Token)
        );
    }

    #[test]
    fn token_for_another_or_unknown_server_never_starts_and_needs_explicit_repair() {
        let configured = "https://new.example";
        let content = url("https://new.example/workspace");
        for token_server in [Some("https://old.example"), None, Some("garbage")] {
            for paired in [
                Some("https://new.example"),
                Some("https://old.example"),
                None,
            ] {
                assert_eq!(
                    decide_connector_start(configured, &content, true, token_server, paired, false),
                    ConnectorStartDecision::Blocked(
                        ConnectorBlockReason::PairingNeedsExplicitRepair
                    ),
                    "token peer {token_server:?}, pairing {paired:?}"
                );
                assert_eq!(
                    decide_connector_start(configured, &content, true, token_server, paired, true),
                    ConnectorStartDecision::Start(ConnectorStartMode::Pair)
                );
            }
        }
    }

    #[test]
    fn token_requires_both_its_own_server_and_the_pairing_record() {
        let configured = "https://aw.example";
        let content = url("https://aw.example/workspace");
        // Provenance matches but the shell record is missing/other: blocked
        // for automatic starts, explicit reconnect may pair again.
        for paired in [None, Some("https://other.example"), Some("garbage")] {
            assert_eq!(
                decide_connector_start(
                    configured,
                    &content,
                    true,
                    Some("https://aw.example"),
                    paired,
                    false
                ),
                ConnectorStartDecision::Blocked(ConnectorBlockReason::PairingNeedsExplicitRepair)
            );
            assert_eq!(
                decide_connector_start(
                    configured,
                    &content,
                    true,
                    Some("https://aw.example"),
                    paired,
                    true
                ),
                ConnectorStartDecision::Start(ConnectorStartMode::Pair)
            );
        }
        // Record matches but token provenance is another server (a failed
        // re-pair after the record was written); never reuse the old token.
        assert_eq!(
            decide_connector_start(
                configured,
                &content,
                true,
                Some("https://old.example"),
                Some("https://aw.example"),
                false
            ),
            ConnectorStartDecision::Blocked(ConnectorBlockReason::PairingNeedsExplicitRepair)
        );
        // A token still present after a failed pair to a new server must not
        // enter Token mode even when the configured server is the token's
        // server and the shell record names the new server.
        assert_eq!(
            decide_connector_start(
                "https://new.example",
                &url("https://new.example/workspace"),
                true,
                Some("https://old.example"),
                Some("https://new.example"),
                false
            ),
            ConnectorStartDecision::Blocked(ConnectorBlockReason::PairingNeedsExplicitRepair)
        );
    }

    #[test]
    fn switching_server_after_a_pairing_blocks_silent_re_pairing() {
        let configured = "https://new.example";
        let content = url("https://new.example/workspace");
        assert_eq!(
            decide_connector_start(
                configured,
                &content,
                false,
                None,
                Some("https://old.example"),
                false
            ),
            ConnectorStartDecision::Blocked(ConnectorBlockReason::PairingNeedsExplicitRepair)
        );
        assert_eq!(
            decide_connector_start(
                configured,
                &content,
                false,
                None,
                Some("https://old.example"),
                true
            ),
            ConnectorStartDecision::Start(ConnectorStartMode::Pair)
        );
    }

    #[test]
    fn prior_pairing_attempt_for_same_server_can_retry_automatically() {
        assert_eq!(
            decide_connector_start(
                "https://aw.example",
                &url("https://aw.example/workspace"),
                false,
                None,
                Some("https://aw.example"),
                false
            ),
            ConnectorStartDecision::Start(ConnectorStartMode::Pair)
        );
    }

    #[test]
    fn login_paths_are_recognized() {
        assert!(is_login_path(&url("https://aw.example/login?next=/")));
        assert!(is_login_path(&url("https://aw.example/portal/login")));
        assert!(is_login_path(&url("https://aw.example/register")));
        assert!(!is_login_path(&url("https://aw.example/workspace")));
        assert!(!is_login_path(&url("https://aw.example/auth/app/boot")));
    }
}
