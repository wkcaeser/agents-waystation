// dsh-mapping: the single client module allowed to know the vendored DSH
// session event contract (INV-12).
//
// Pipeline position:
//
//   ConversationEvent[] --client-core/v2 fold--> SessionViewModel
//     --this module--> SessionEventWindow -> stock DSH ui-chat
//
// Public surface:
//   * `toDshEventWindow(vm, options)` — pure ViewModel -> DSH window projection;
//   * `DSH_MAPPING_REVISION` / `mappingCoverage()` — upgrade/golden-test stamps;
//   * structural DSH types (`types.ts`) and the boundary seq offsets.
//
// The module deliberately does not import the DSH runtime or `aw-events.ts`:
// the vendored packages are resolved by the boot bundle, while this file only
// typechecks against client-core's ViewModel and emits plain objects.

export * from "./types";
export * from "./events";
