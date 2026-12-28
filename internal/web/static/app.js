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
  // The time of a line, to the second and as it is here.
  function moments() {
    const today = new Date().toDateString();
    for (const time of all("time[data-moment]")) {
      const at = new Date(time.dateTime);
      const clock = at.toLocaleTimeString([], { hour12: false });
      const text = at.toDateString() === today ? clock : `${at.toLocaleDateString([], { day: "2-digit", month: "2-digit" })} ${clock}`;
      if (time.textContent !== text) time.textContent = text;
      if (!time.title) time.title = time.dateTime;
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
  const words = document.getElementById("words");
  document.addEventListener("keydown", (event) => {
    if (event.ctrlKey || event.metaKey || event.altKey) return;
    const writing = document.activeElement?.matches("input, textarea, select");
    if (event.key === "/" && !writing) { event.preventDefault(); (filter ?? words)?.focus(); }
    if (event.key === "Escape" && document.activeElement === filter) { filter.value = ""; find(); filter.blur(); }
    // In a field with several lines, Enter asks and Shift with Enter makes a line.
    if (event.key === "Enter" && !event.shiftKey && document.activeElement === words && words.form) { event.preventDefault(); words.form.requestSubmit(); }
  });

  // A choice is asked for at once. What is written waits for Enter.
  const ask = document.getElementById("ask");
  ask?.addEventListener("change", (event) => { if (event.target !== words) ask.requestSubmit(); });
  // An address without what was not chosen is one that somebody can read.
  ask?.addEventListener("formdata", (event) => { for (const [name, value] of [...event.formData]) if (!value) event.formData.delete(name); });

  // Whether the page is up to date.
  const link = document.getElementById("link");
  function online(yes) {
    link.textContent = yes ? "live" : "connection lost";
    link.classList.toggle("lost", !yes);
  }
  document.addEventListener("htmx:sse:after:connection", (event) => online(event.detail.connection.status < 400));
  document.addEventListener("htmx:sse:error", () => online(false));
  document.addEventListener("gone", () => location.reload());
  if (document.querySelector("[hx-sse\\:connect]")) setTimeout(() => { if (!link.textContent) online(false); }, 8000);

  // Charts. The library is only fetched where there is one.
  const library = document.querySelector("script[data-charts]")?.dataset.charts;
  const color = (name) => getComputedStyle(document.documentElement).getPropertyValue(name).trim();
  const tones = [color("--good"), color("--warn"), color("--busy"), "#ff9de2", "#ffa053", "#b6a1ff", "#7fe0c3", "#d3d3d3"];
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
    const bytes = unit === "bytes" || unit === "speed";
    const names = bytes ? ["B", "KB", "MB", "GB", "TB"] : ["", "k", "M", "G", "T"], base = bytes ? 1024 : 1000;
    if (!bytes && Math.abs(value) < 10000) return String(Number(value.toPrecision(4)));
    let step = 0;
    while (Math.abs(value) >= base && step < names.length - 1) { value /= base; step++; }
    const text = value >= 100 || Number.isInteger(value) ? Math.round(value) : value.toFixed(1);
    return `${text}${bytes ? " " : ""}${names[step]}${unit === "speed" ? "/s" : ""}`;
  }
  // Steps that are round in the units of memory: 32, 64 or 128 MB and not 95.4.
  const step = (highest) => 2 ** Math.ceil(Math.log2(Math.max(highest, 1) / 4));
  const make = (name, props = {}, ...children) => {
    const element = Object.assign(document.createElement(name), props);
    element.append(...children);
    return element;
  };

  async function draw(box) {
    const fixed = box.dataset.fixed;
    const range = box.dataset.range = fixed ?? box.dataset.range ?? sessionStorage.getItem("range") ?? "24h";
    let chart;
    try {
      const answer = await fetch(fixed ? box.dataset.chart : `${box.dataset.chart}?range=${range}`);
      if (!answer.ok) throw new Error(answer.statusText);
      chart = await answer.json();
      await load();
    } catch {
      return; // what is drawn stays, and the next round tries again
    }
    if (!box.isConnected || range !== box.dataset.range || !chart.lines.some((line) => line.points.length)) return;
    let plot = drawn.get(box);
    if (!plot) {
      const ranges = make("span", { className: "ranges" }, ...(fixed ? [] : ["1h", "6h", "24h", "7d"]).map((back) =>
        make("button", { type: "button", textContent: back, onclick: () => {
          sessionStorage.setItem("range", back);
          for (const other of all("[data-chart]:not([data-fixed])")) { other.dataset.range = back; draw(other); }
        } })));
      const area = make("div", { className: "plot", role: "img", ariaLabel: `Chart: ${box.dataset.name}` });
      box.replaceChildren(make("div", { className: "bar" }, make("span", { className: "names" }), ranges), area);
      plot = window.echarts.init(area, null, { renderer: "canvas" });
      if (!fixed) { plot.group = "all"; window.echarts.connect("all"); }
      new ResizeObserver(() => plot.resize()).observe(area);
      drawn.set(box, plot);
    }
    for (const button of all(".ranges button", box)) button.ariaPressed = String(button.textContent === range);
    const tone = (line, i) => line.limit ? quiet : line.bad ? color("--bad") : tones[i % tones.length];
    const sum = (line) => line.points.reduce((all, [, value]) => all + value, 0);
    box.querySelector(".names").replaceChildren(...("unnamed" in box.dataset ? [] : chart.lines).map((line, i) => {
      const now = chart.bars ? sum(line) : line.points.at(-1)?.[1];
      return make("span", { className: `legend ${line.bad ? "bad" : line.limit || chart.bars ? "limit" : `c${i % tones.length}`}`, textContent: `${line.name} ${now === undefined ? "" : amount(now, chart.unit)}` });
    }));
    const highestOf = (lines) => Math.max(0, ...lines.flatMap((line) => line.points.map(([, value]) => value)));
    // A limit that is far away would press the lines flat. It is still named above the chart.
    const used = highestOf(chart.lines.filter((line) => !line.limit));
    const shown = chart.lines.filter((line) => !line.limit || highestOf([line]) <= 3 * used);
    const highest = highestOf(shown);
    const axis = chart.unit === "percent" ? { min: 0, max: 100, interval: 50 }
      : chart.unit === "bytes" || chart.unit === "speed" ? { min: 0, max: Math.ceil(highest / step(highest)) * step(highest), interval: step(highest) }
      : { splitNumber: 3, minInterval: chart.bars ? 1 : undefined };
    const text = { color: quiet, fontFamily: "Plex Mono, monospace", fontSize: 12 };
    plot.setOption({
      animation: false,
      grid: { left: 4, right: 4, top: 10, bottom: 2, containLabel: true },
      xAxis: { type: "time", axisLabel: { ...text, hideOverlap: true }, axisLine: { lineStyle: { color: "#3a3a3a" } }, axisTick: { show: false }, splitLine: { show: false } },
      yAxis: { type: "value", ...axis, axisLabel: { ...text, formatter: (value) => amount(value, chart.unit) }, splitLine: { lineStyle: { color: "#1d1d1d" } } },
      tooltip: {
        trigger: "axis", confine: true, backgroundColor: "#000", borderColor: "#f2f2f2", borderRadius: 0, padding: 8, textStyle: { color: "#f2f2f2" },
        axisPointer: { type: "line", lineStyle: { color: "#f2f2f2", type: "solid", width: 1 } },
        // An element and not a text: the page allows no styles inside of a text.
        formatter: (points) => make("div", { className: "tip" }, make("div", { textContent: new Date(points[0].value[0]).toLocaleString() }),
          ...points.slice(0, 10).map((point) => make("div", { textContent: `${point.seriesName.slice(0, 90)}: ${amount(point.value[1], chart.unit)}` }))),
      },
      series: shown.map((line, i) => chart.bars ? {
        // What failed stands in front of all, and is a part of it.
        name: line.name, type: "bar", barGap: "-100%", barCategoryGap: "20%", data: line.points.map(([at, value]) => [at * 1000, value]),
        itemStyle: { color: line.bad ? tone(line, i) : "#5a5a5a" }, z: line.bad ? 3 : 2, emphasis: { disabled: true },
      } : {
        name: line.name, type: "line", showSymbol: line.points.length < 3, data: line.points.map(([at, value]) => [at * 1000, value]),
        lineStyle: { width: 1.5, color: tone(line, i), type: line.limit ? "dashed" : "solid" }, itemStyle: { color: tone(line, i) },
        areaStyle: line.limit || shown.length > 4 ? undefined : { color: tone(line, i), opacity: 0.08 }, emphasis: { disabled: true },
      }),
    }, { notMerge: true });
  }
  function charts() {
    if (!library) return;
    for (const [box, plot] of drawn) if (!box.isConnected) { plot.dispose(); drawn.delete(box); }
    for (const box of all("[data-chart]")) if (!box.dataset.range) draw(box);
  }

  function refresh() { tick(); moments(); find(); charts(); }
  document.addEventListener("htmx:after:swap", refresh);
  refresh();
  setInterval(tick, 1000);
  setInterval(() => { if (library && !document.hidden) all("[data-chart]").forEach(draw); }, 60000);
})();
