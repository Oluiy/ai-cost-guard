// FitGuard dashboard login page. Posts the form as JSON to
// /dashboard/login and goes to /dashboard on success. Plain script, no
// framework or build step, like dashboard.js.
(function () {
  "use strict";

  initTheme();

  var form = document.getElementById("login-form");
  var errorEl = document.getElementById("login-error");
  var submitBtn = document.getElementById("login-submit");

  form.addEventListener("submit", function (e) {
    e.preventDefault();
    setError("");
    submitBtn.disabled = true;

    fetch("/dashboard/login", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        username: document.getElementById("login-username").value,
        password: document.getElementById("login-password").value,
      }),
    })
      .then(function (res) {
        if (res.ok) {
          window.location.href = "/dashboard";
          return;
        }
        return res.json().then(function (body) {
          throw new Error((body.error && body.error.message) || "Login failed");
        });
      })
      .catch(function (err) {
        setError(err.message || "Login failed. Try again.");
        submitBtn.disabled = false;
      });
  });

  function setError(msg) {
    errorEl.textContent = msg;
    errorEl.classList.toggle("visible", !!msg);
  }

  // Same as dashboard.js's initTheme: cycles dark, light, system, and is
  // not saved. Keep the two in step.
  function initTheme() {
    var btn = document.getElementById("theme-toggle");
    btn.addEventListener("click", function () {
      var root = document.documentElement;
      var current = root.getAttribute("data-theme");
      if (current === "dark") root.setAttribute("data-theme", "light");
      else if (current === "light") root.removeAttribute("data-theme");
      else root.setAttribute("data-theme", "dark");
    });
  }
})();
