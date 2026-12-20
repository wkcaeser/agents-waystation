//! Pure origin/trust helpers shared by the desktop shell.
//!
//! The remote waystation web client runs inside the privileged `content`
//! webview. Nothing in this module touches Tauri runtime state so every rule
//! can be unit-tested without launching an app; the shell feeds it the
//! user-configured server URL, the content webview URL and the persisted
//! connector pairing.

use tauri::Url;

const LOGIN_PATH_PREFIXES: [&str; 3] = ["/login", "/register", "/portal"];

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
/// the bundled `tauri.localhost` app origin is never a valid server.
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

/// Central auto-start / auto-pair policy.
///
/// * The content webview must be on the configured server origin.
/// * A stored connector token is reused only when the shell's pairing record
///   names the same configured origin.
/// * The automatic monitor may create a pairing code only for a first pairing
///   (no token and no prior pairing record) or while retrying a pairing attempt
///   recorded for the same server. Once a pairing/token exists for another (or
///   unknown) server, only an explicit user action may pair again.
pub(crate) fn decide_connector_start(
    configured_server: &str,
    content_url: &Url,
    has_token: bool,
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
    if has_token && pairing_matches {
        return ConnectorStartDecision::Start(ConnectorStartMode::Token);
    }
    if explicit {
        return ConnectorStartDecision::Start(ConnectorStartMode::Pair);
    }
    match (has_token, paired_present) {
        // Fresh machine: nothing paired yet, and the content view is on the
        // configured server, so the first automatic pairing is allowed.
        (false, None) => ConnectorStartDecision::Start(ConnectorStartMode::Pair),
        // A previous automatic pairing attempt for this same server did not
        // leave a token; let the monitor retry it.
        (false, Some(_)) if pairing_matches => {
            ConnectorStartDecision::Start(ConnectorStartMode::Pair)
        }
        // Token and/or pairing record belongs to another server (or a legacy
        // record-less token); only an explicit reconnect may replace it.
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
            decide_connector_start(configured, &content, false, None, false),
            ConnectorStartDecision::Start(ConnectorStartMode::Pair)
        );
        assert_eq!(
            decide_connector_start(
                configured,
                &url("https://evil.example/workspace"),
                false,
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
                true
            ),
            ConnectorStartDecision::Start(ConnectorStartMode::Token)
        );
    }

    #[test]
    fn token_for_another_or_unknown_server_never_starts_and_needs_explicit_repair() {
        let configured = "https://new.example";
        let content = url("https://new.example/workspace");
        for paired in [Some("https://old.example"), None, Some("garbage")] {
            assert_eq!(
                decide_connector_start(configured, &content, true, paired, false),
                ConnectorStartDecision::Blocked(ConnectorBlockReason::PairingNeedsExplicitRepair)
            );
            assert_eq!(
                decide_connector_start(configured, &content, true, paired, true),
                ConnectorStartDecision::Start(ConnectorStartMode::Pair)
            );
        }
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
