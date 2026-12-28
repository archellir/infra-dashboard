// What a page cannot do by itself: say how long ago something was, filter, tell whether it is
// up to date, and draw. Everything else is made by the server.
"use strict";
(() => {
  const all = (selector, from = document) => [...from.querySelectorAll(selector)];

  // Times. The server writes them in UTC, and here they become "5 min ago".
  const steps = [[60, 1, "s"], [3600, 60, "min"], [48 * 3600, 3600, "h"], [Infinity, 86400, "d"]];
  function long(seconds) {
    const [, size, unit] = steps.find(([below]) => seconds < below);
    return `${Math.floor(seconds / size)} ${unit}`;
  }
  const ago = (seconds) => seconds < 0 ? `in ${long(-seconds)}` : `${long(seconds)} ago`;
  function tick() {
    const now = Date.now();
    for (const time of all("time[data-ago], time[data-for]")) {
      const at = new Date(time.dateTime);
      const seconds = (now - at) / 1000;
      const text = "for" in time.dataset ? `for ${long(Math.max(0, seconds))}` : ago(seconds);
      if (time.textContent !== text) time.textContent = text;
      if (!time.title) time.title = at.toLocaleString();
    }
  }

  // The filter stays when the list is replaced.
  const filter = document.getElementById("filter");
  function find() {
    if (!filter) return;
    const words = filter.value.toLowerCase().split(/\s+/).filter(Boolean);
    for (const row of all("[data-find]")) {
      const text = row.dataset.find.toLowerCase();
      row.hidden = !words.every((word) => text.includes(word));
    }
  }
  filter?.addEventListener("input", find);
  document.addEventListener("keydown", (event) => {
    if (!filter || event.ctrlKey || event.metaKey || event.altKey) return;
    if (event.key === "/" && document.activeElement !== filter) { event.preventDefault(); filter.focus(); }
    if (event.key === "Escape" && document.activeElement === filter) { filter.value = ""; find(); filter.blur(); }
  });

  // Whether the page is up to date.
  const link = document.getElementById("link");
  function online(yes) {
    link.textContent = yes ? "live" : "connection lost";
    link.classList.toggle("lost", !yes);
  }
  document.addEventListener("htmx:sse:after:connection", (event) => online(event.detail.connection.status < 400));
  document.addEventListener("htmx:sse:error", () => online(false));
  document.addEventListener("gone", () => location.reload());

  // Charts. The library is only fetched where there is one.
  const library = document.querySelector("script[data-charts]")?.dataset.charts;
  const tones = ["--good", "--warn", "--busy"].map((name) => getComputedStyle(document.documentElement).getPropertyValue(name).trim());
  tones.push("#ff9de2");
  const quiet = "#9a9a9a";
  const drawn = new Map();
  let loading;
  const load = () => loading ??= new Promise((done, failed) => {
    const script = document.createElement("script");
    script.src = library;
    script.onload = () => done(window.echarts);
    script.onerror = () => { loading = undefined; failed(new Error("no chart library")); };
    document.head.append(script);
  });
  function amount(value, unit) {
    if (unit === "percent") return `${Math.round(value)}%`;
    const names = ["B", "KB", "MB", "GB", "TB"];
    let step = 0;
    while (value >= 1024 && step < names.length - 1) { value /= 1024; step++; }
    return `${value >= 100 || Number.isInteger(value) ? Math.round(value) : value.toFixed(1)} ${names[step]}`;
  }
  // Steps that are round in the units of memory: 32, 64 or 128 MB and not 95.4.
  const step = (highest) => 2 ** Math.ceil(Math.log2(Math.max(highest, 1) / 4));
  const make = (name, props = {}, ...children) => {
    const element = Object.assign(document.createElement(name), props);
    element.append(...children);
    return element;
  };

  async function draw(box) {
    const range = box.dataset.range ??= sessionStorage.getItem("range") ?? "24h";
    let charts;
    try {
      const answer = await fetch(`${box.dataset.chart}?range=${range}`);
      if (!answer.ok) throw new Error(answer.statusText);
      charts = await answer.json();
      await load();
    } catch {
      return; // what is drawn stays, and the next round tries again
    }
    const chart = charts[0];
    if (!box.isConnected || range !== box.dataset.range || !chart?.lines.some((line) => line.points.length)) return;
    let plot = drawn.get(box);
    if (!plot) {
      const ranges = make("span", { className: "ranges" }, ...["1h", "6h", "24h", "7d"].map((back) =>
        make("button", { type: "button", textContent: back, onclick: () => {
          sessionStorage.setItem("range", back);
          for (const other of all("[data-chart]")) { other.dataset.range = back; draw(other); }
        } })));
      const area = make("div", { className: "plot", role: "img", ariaLabel: `Chart: ${box.dataset.name}` });
      box.replaceChildren(make("div", { className: "bar" }, make("span", { className: "names" }), ranges), area);
      plot = window.echarts.init(area, null, { renderer: "canvas" });
      plot.group = "all";
      window.echarts.connect("all");
      new ResizeObserver(() => plot.resize()).observe(area);
      drawn.set(box, plot);
    }
    for (const button of all(".ranges button", box)) button.ariaPressed = String(button.textContent === range);
    const tone = (line, i) => line.limit ? quiet : tones[i % tones.length];
    box.querySelector(".names").replaceChildren(...chart.lines.flatMap((line, i) => {
      const last = line.points.at(-1);
      const name = make("span", { className: `legend ${line.limit ? "limit" : `c${i % tones.length}`}`, textContent: `${line.name} ${last ? amount(last[1], chart.unit) : ""}` });
      return [name, "  "];
    }));
    const highestOf = (lines) => Math.max(0, ...lines.flatMap((line) => line.points.map(([, value]) => value)));
    // A limit that is far away would press the lines flat. It is still named above the chart.
    const used = highestOf(chart.lines.filter((line) => !line.limit));
    const shown = chart.lines.filter((line) => !line.limit || highestOf([line]) <= 3 * used);
    const highest = highestOf(shown);
    const axis = chart.unit === "percent" ? { max: 100, interval: 50 } : { max: Math.ceil(highest / step(highest)) * step(highest), interval: step(highest) };
    const text = { color: quiet, fontFamily: "Plex Mono, monospace", fontSize: 12 };
    plot.setOption({
      animation: false,
      grid: { left: 4, right: 4, top: 10, bottom: 2, containLabel: true },
      xAxis: { type: "time", axisLabel: { ...text, hideOverlap: true }, axisLine: { lineStyle: { color: "#3a3a3a" } }, axisTick: { show: false }, splitLine: { show: false } },
      yAxis: { type: "value", min: 0, ...axis, axisLabel: { ...text, formatter: (value) => amount(value, chart.unit) }, splitLine: { lineStyle: { color: "#1d1d1d" } } },
      tooltip: {
        trigger: "axis", confine: true, backgroundColor: "#000", borderColor: "#f2f2f2", borderRadius: 0, padding: 8, textStyle: { color: "#f2f2f2" },
        axisPointer: { type: "line", lineStyle: { color: "#f2f2f2", type: "solid", width: 1 } },
        // An element and not a text: the page allows no styles inside of a text.
        formatter: (points) => make("div", { className: "tip" }, make("div", { textContent: new Date(points[0].value[0]).toLocaleString() }),
          ...points.map((point) => make("div", { textContent: `${point.seriesName}: ${amount(point.value[1], chart.unit)}` }))),
      },
      series: shown.map((line, i) => ({
        name: line.name, type: "line", showSymbol: false, data: line.points.map(([at, value]) => [at * 1000, value]),
        lineStyle: { width: 1.5, color: tone(line, i), type: line.limit ? "dashed" : "solid" }, itemStyle: { color: tone(line, i) },
        areaStyle: line.limit ? undefined : { color: tone(line, i), opacity: 0.08 }, emphasis: { disabled: true },
      })),
    }, { notMerge: true });
  }
  function charts() {
    if (!library) return;
    for (const [box, plot] of drawn) if (!box.isConnected) { plot.dispose(); drawn.delete(box); }
    for (const box of all("[data-chart]")) if (!box.dataset.range) draw(box);
  }

  function refresh() { tick(); find(); charts(); }
  document.addEventListener("htmx:after:swap", refresh);
  refresh();
  setInterval(tick, 1000);
  setInterval(() => { if (library && !document.hidden) all("[data-chart]").forEach(draw); }, 60000);
})();
