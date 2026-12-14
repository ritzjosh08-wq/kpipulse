// Runs before first paint (classic script in <head>) so the page never
// flashes the wrong theme: the saved choice, else the OS preference.
(function () {
  try {
    var t = localStorage.getItem("kp.theme");
    if (t !== "light" && t !== "dark") {
      t = window.matchMedia("(prefers-color-scheme: light)").matches ? "light" : "dark";
    }
    document.documentElement.setAttribute("data-theme", t);
  } catch (e) {
    /* storage disabled: keep the default dark theme */
  }
})();
