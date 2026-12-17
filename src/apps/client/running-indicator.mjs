// RunningStatus owns the timer, live region and layout, but DSH does not
// expose a Slot for its decorative mark. Override just that child at build
// time so re-vendoring never silently brings the whale back.
export function withWaystationRunningMark(source) {
  const stock = '(0,react_jsx_runtime.jsx)(RunningWhaleTail,{})'
  const anchor = `className:ChatView_module_css_default.runningContent,children:[${stock},`
  if (!source.includes(anchor) || source.split(stock).length !== 2) {
    throw new Error('DSH chat running indicator changed: review the AW branding overlay and run the running-indicator browser test')
  }
  const mark = '(0,react_jsx_runtime.jsx)(`span`,{'
    + 'className:ChatView_module_css_default.runningIcon,'
    + '"data-aw-running-mark":true,"aria-hidden":true,'
    + 'style:{display:`inline-flex`,alignItems:`center`,justifyContent:`center`,'
    + 'borderRadius:`4px`,background:`#9ecbff`,color:`#0b0b0e`,'
    + 'fontSize:`9px`,fontWeight:700,letterSpacing:`-0.04em`},children:`AW`})'
  return source.replace(anchor, anchor.replace(stock, mark))
}
