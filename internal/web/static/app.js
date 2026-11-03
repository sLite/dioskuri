"use strict";

document.addEventListener("DOMContentLoaded", () => {
  for (const form of document.querySelectorAll("form[data-confirm]")) {
    form.addEventListener("submit", (e) => {
      if (!confirm(form.dataset.confirm)) e.preventDefault();
    });
  }

  const log = document.getElementById("log");
  if (!log || !log.dataset.live) return;
  const progress = document.getElementById("progress");
  const bar = document.getElementById("progress-bar");
  const events = new EventSource("/events");
  // Every (re)connect replays the agent's backlog, so start from empty.
  events.addEventListener("open", () => { log.textContent = ""; });
  events.addEventListener("log", (e) => {
    const atBottom = log.scrollTop + log.clientHeight >= log.scrollHeight - 4;
    log.textContent += JSON.parse(e.data) + "\n";
    if (atBottom) log.scrollTop = log.scrollHeight;
  });
  events.addEventListener("progress", (e) => {
    const text = JSON.parse(e.data);
    progress.textContent = text;
    // Progress lines read "<module>: 45.2%, ..."; CSSOM writes are CSP-safe.
    const m = /:\s*([\d.]+)%/.exec(text);
    if (bar && m) bar.style.width = Math.min(100, parseFloat(m[1])) + "%";
  });
  // The timeline arrives as JSON: [{name, state}, ...].
  events.addEventListener("steps", (e) => {
    const steps = JSON.parse(JSON.parse(e.data));
    for (const s of steps) {
      const li = document.querySelector(`#steps li[data-step="${CSS.escape(s.name)}"]`);
      if (li) li.className = "st-" + s.state;
    }
  });
  events.addEventListener("state", () => {
    events.close();
    setTimeout(() => location.assign("/"), 500);
  });
});
