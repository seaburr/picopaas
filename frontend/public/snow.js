/* Holiday snow: a fixed canvas of drifting flakes. Dependency-free, no inline script (CSP script-src 'self').
   window.ppSnow = {start(), stop()}; auto-starts only when the script tag has data-autostart.
   Does nothing under prefers-reduced-motion, and pauses while the tab is hidden. */
(function () {
  "use strict";
  var me = document.currentScript;
  var autostart = !!(me && me.hasAttribute("data-autostart"));
  var canvas = null, ctx = null, flakes = [], raf = 0, running = false, w = 0, h = 0, dpr = 1;

  function reduced() {
    return !!(window.matchMedia && window.matchMedia("(prefers-reduced-motion: reduce)").matches);
  }
  function count() { return Math.max(30, Math.min(80, Math.round((w * h) / 18000))); }
  function make(top) {
    return { x: Math.random() * w, y: top ? -10 : Math.random() * h, r: 1 + Math.random() * 2.2,
             v: 22 + Math.random() * 34, ph: Math.random() * 6.28, sw: 8 + Math.random() * 18 };
  }
  function resize() {
    if (!canvas) return;
    dpr = Math.min(window.devicePixelRatio || 1, 2);
    w = window.innerWidth; h = window.innerHeight;
    canvas.width = Math.round(w * dpr); canvas.height = Math.round(h * dpr);
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    var n = count();
    while (flakes.length < n) flakes.push(make(false));
    flakes.length = n;
  }
  var last = 0;
  function frame(t) {
    raf = 0;
    if (!running || document.hidden) return;
    var dt = Math.min((t - (last || t)) / 1000, 0.1);
    last = t;
    ctx.clearRect(0, 0, w, h);
    ctx.fillStyle = "rgba(255,255,255,0.85)";
    ctx.shadowColor = "rgba(0,0,0,0.25)"; ctx.shadowBlur = 2;
    for (var i = 0; i < flakes.length; i++) {
      var f = flakes[i];
      f.y += f.v * dt; f.ph += dt * 0.8;
      var x = f.x + Math.sin(f.ph) * f.sw;
      if (f.y > h + 10) { flakes[i] = f = make(true); }
      ctx.beginPath(); ctx.arc(x, f.y, f.r, 0, 6.2832); ctx.fill();
    }
    raf = requestAnimationFrame(frame);
  }
  function onVis() {
    if (running && !document.hidden && !raf) { last = 0; raf = requestAnimationFrame(frame); }
  }
  function start() {
    if (running || reduced()) return;
    canvas = document.createElement("canvas");
    canvas.setAttribute("aria-hidden", "true");
    canvas.setAttribute("data-pp-snow", "");
    canvas.style.cssText = "position:fixed;inset:0;width:100%;height:100%;pointer-events:none;z-index:50";
    ctx = canvas.getContext("2d");
    if (!ctx) { canvas = null; return; }
    document.body.appendChild(canvas);
    running = true; flakes = [];
    resize();
    window.addEventListener("resize", resize);
    document.addEventListener("visibilitychange", onVis);
    raf = requestAnimationFrame(frame);
  }
  function stop() {
    running = false;
    if (raf) cancelAnimationFrame(raf);
    raf = 0;
    window.removeEventListener("resize", resize);
    document.removeEventListener("visibilitychange", onVis);
    if (canvas && canvas.parentNode) canvas.parentNode.removeChild(canvas);
    canvas = ctx = null; flakes = [];
  }
  window.ppSnow = { start: start, stop: stop };
  if (autostart) start();
})();
