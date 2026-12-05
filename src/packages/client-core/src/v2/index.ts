// Client-core v2: pure conversation event pipeline (no React/DSH/transport impl).
//
// Layers:
//   EventLogStore (eventLog.ts)  contiguous bounded event window
//   foldSession  (fold.ts)       pure events -> SessionViewModel
//   SessionSyncController        WTP v2 sync loop over an abstract V2Transport
//   types/errors                 view model + typed error surface

export * from "./types";
export * from "./errors";
export * from "./eventLog";
export * from "./fold";
export * from "./sync";
export * from "./socket";
