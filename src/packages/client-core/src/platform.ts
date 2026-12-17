// Platform contract shared by the Web, desktop and mobile shells.
//
// This module is deliberately dependency-free: client-core must not import
// React, Tauri or Node APIs. Shells provide the concrete implementation and the
// React UI only talks to this interface, so platform branches stay outside
// business components.

export type PlatformKind = "web" | "desktop" | "android" | "ios";

export interface AppInfo {
  /** Shell type. Business logic must not branch on this value. */
  kind: PlatformKind;
  /** Shell/app version; display-only unless a spec says otherwise. */
  version: string;
  /** Optional human-readable name for settings/about screens. */
  name?: string;
}

/**
 * Token and other sensitive values. Web can only provide session-scoped
 * browser storage today; desktop/mobile shells must back this with the OS
 * credential store (Keychain/Keystore). Callers must not assume availability.
 */
export interface SecureStorage {
  isAvailable(): boolean;
  get(key: string): Promise<string | null>;
  set(key: string, value: string): Promise<void>;
  remove(key: string): Promise<void>;
}

export type NotificationPermissionState = "granted" | "denied" | "default" | "unsupported";

export interface NotificationPayload {
  title: string;
  body?: string;
  tag?: string;
  /** In-app target opened when the user clicks the notification. */
  deepLink?: string;
  data?: Record<string, string>;
}

export type NotificationClickHandler = (payload: NotificationPayload) => void;

export interface NotificationSink {
  /** Current OS/browser permission without prompting. */
  permission(): NotificationPermissionState;
  /** Ask once; shells may return "unsupported" when notifications do not exist. */
  requestPermission(): Promise<NotificationPermissionState>;
  /** Show a local notification. Returns false when unavailable or denied. */
  show(payload: NotificationPayload): Promise<boolean>;
  /** Subscribe to clicks; returns an unsubscribe function. */
  onClick(handler: NotificationClickHandler): () => void;
}

export interface FilePickerOptions {
  multiple?: boolean;
  /** Comma-separated accept list, e.g. "image/png,image/jpeg". */
  accept?: string;
}

export interface ShareOptions {
  title?: string;
  text?: string;
}

export interface SaveOptions {
  fileName?: string;
}

export interface FilePicker {
  pickImages(options?: FilePickerOptions): Promise<File[]>;
  pickFile(options?: FilePickerOptions): Promise<File | null>;
  /** Native share sheet. Returns false when sharing is unsupported. */
  share(files: File[], options?: ShareOptions): Promise<boolean>;
  /** Save/download a file. Returns false when unsupported. */
  save(file: File, options?: SaveOptions): Promise<boolean>;
}

export interface DeepLinkTarget {
  url: string;
  sessionId?: string;
  noticeId?: string;
}

export interface DeepLinkSink {
  /** Consume a pending deep link once; null when there is nothing to route. */
  consume(): Promise<DeepLinkTarget | null>;
  /** Subscribe to links received while the app is running. */
  subscribe(handler: (target: DeepLinkTarget) => void): () => void;
}

export interface ConnectivityMonitor {
  isOnline(): boolean;
  /** True when the current network is metered (best-effort). */
  isMetered?(): boolean;
  /** Subscribe to online/offline transitions. */
  subscribe(handler: (online: boolean) => void): () => void;
}

/**
 * Foreground/background visibility for notification and polling decisions.
 * Optional: shells without lifecycle support are treated as visible (fewer
 * notifications, never a crash).
 */
export interface AppLifecycle {
  isVisible(): boolean;
  subscribe(handler: (visible: boolean) => void): () => void;
}

export type ConnectorStatus = "stopped" | "starting" | "running" | "error" | "unknown";

export interface ConnectorStartOptions {
  serverURL: string;
  pairCode?: string;
}

/**
 * Desktop-only sidecar bridge. It must never expose the sidecar token to the
 * UI: pairing uses a one-time code and the token stays in the shell process.
 */
export interface ConnectorBridge {
  start(options: ConnectorStartOptions): Promise<void>;
  stop(): Promise<void>;
  status(): Promise<ConnectorStatus>;
}

export interface Platform {
  appInfo: AppInfo;
  secureStorage: SecureStorage;
  notifications: NotificationSink;
  files: FilePicker;
  deepLinks: DeepLinkSink;
  connectivity: ConnectivityMonitor;
  lifecycle?: AppLifecycle;
  connector?: ConnectorBridge;
}
