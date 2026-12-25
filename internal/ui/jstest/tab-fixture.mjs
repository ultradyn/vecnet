// A browser tab that a test hides and shows. Not a test file.
export function fakeTab(hidden = false) {
  const watchers = new Set();
  return {
    hidden: () => hidden,
    onChange(fn) { watchers.add(fn); return () => watchers.delete(fn); },
    set(next) { hidden = next; for (const fn of [...watchers]) fn(); },
    watchers: () => watchers.size,
  };
}
