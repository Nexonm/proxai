// A hidden WebKit page can receive a backlog of view events when it resumes.
// Render the latest state once per frame, rather than replaying every event
// (each Routes render also asks Go for data).
export function visibleView(render, page = document, frame = requestAnimationFrame) {
  let latest = null;
  let scheduled = false;
  const update = (view) => {
    latest = view;
    if (page.hidden || scheduled) return;
    scheduled = true;
    frame(() => {
      scheduled = false;
      if (!page.hidden && latest) render(latest);
    });
  };
  page.addEventListener("visibilitychange", () => {
    if (!page.hidden && latest) update(latest);
  });
  return update;
}

// Share one pending read, including the follow-up work that consumes its result.
// Timers, view events and window focus must not start parallel copies of it.
export function coalesceRead(read) {
  let pending = null;
  return (...args) => {
    if (!pending) {
      pending = Promise.resolve().then(() => read(...args)).finally(() => { pending = null; });
    }
    return pending;
  };
}
