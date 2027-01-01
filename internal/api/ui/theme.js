// Applies the saved theme before the page paints; app.js has
// the button that changes it.
"use strict";
try {
  if (localStorage.getItem("holocron-theme") === "dark") document.documentElement.dataset.theme = "dark";
} catch (e) { /* no storage: light */ }
