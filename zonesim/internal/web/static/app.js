// 网页前端：定时拉取 /api/state，渲染区域写指针、文件摆放与打开数量曲线。
const $ = (id) => document.getElementById(id);
const stateClass = {
  EMPTY: "s-EMPTY", IMPLICIT_OPEN: "s-IMPLICIT_OPEN", EXPLICIT_OPEN: "s-EXPLICIT_OPEN",
  CLOSED: "s-CLOSED", FULL: "s-FULL", READ_ONLY: "s-READ_ONLY",
  OFFLINE: "s-OFFLINE", NOT_WP: "s-NOT_WP",
};

async function getState() {
  const r = await fetch("/api/state");
  return r.json();
}

function fmt(n) { return Number(n).toLocaleString("zh-CN"); }

function renderMetrics(s) {
  const w = s.snapshot.waste;
  const cards = [
    ["进度", `${s.progress}/${s.totalEvents}`, `虚拟时间 第 ${Math.floor(s.virtualSec / 86400) + 1} 天`],
    ["打开区域", `${s.open} / ${s.maxOpen}`, "隐式+显式"],
    ["激活区域", `${s.active} / ${s.maxActive}`, "打开+关闭"],
    ["存活扫描件", fmt(s.snapshot.liveFiles), `累计写入 ${fmt(s.snapshot.totalFiles)}`],
    ["顺序区占用", `${fmt(s.snapshot.seqUsedBytes)} B`, `容量 ${fmt(s.snapshot.seqCapacity)} B`],
    ["普通区(索引)", `${fmt(s.snapshot.convUsedBytes)} B`, s.snapshot.indexSpilled ? "已溢出到顺序区" : "索引在普通区"],
    ["补零浪费", fmt(w.paddingWaste) + " B", "补空策略口径"],
    ["拼包浪费", fmt(w.packingWaste) + " B", "拼包策略口径"],
    ["待回收死数据", fmt(w.deadBytes) + " B", "等区域清空复用"],
    ["容量尾部浪费", fmt(w.capacityTailWaste) + " B", "容量<地址范围"],
  ];
  $("metrics").innerHTML = cards.map(([k, v, sub]) =>
    `<div class="metric"><div class="k">${k}</div><div class="v">${v}</div><div class="sub">${sub}</div></div>`
  ).join("");
}

function renderZones(s) {
  $("zones").innerHTML = s.zones.map((z) => {
    const cap = z.capacity || z.length;
    const wpPct = cap ? Math.min(100, (z.wp / cap) * 100) : 0;
    const tailPct = z.length ? (z.capTail / z.length) * 100 : 0;
    const marks = (z.files || []).map((f) => {
      const left = cap ? (f.off / cap) * 100 : 0;
      return `<div class="filemark" style="left:${left}%" title="#${f.fileId} ${f.name}"></div>`;
    }).join("");
    const fileList = (z.files || []).slice(0, 40).map((f) =>
      `<div class="f">#${f.fileId} ${f.name} · 偏移 ${f.off} · ${f.len}B</div>`
    ).join("") || `<div class="f">（无扫描件）</div>`;
    const idxTag = z.indexOnly ? `<span class="tag-idx">索引溢出区</span>` : "";
    return `
    <div class="zone ${stateClass[z.state] || ""}">
      <div class="zone-head">
        <span class="zone-id">区域 ${z.id} ${idxTag}</span>
        <span class="zone-state chip ${z.state === "NOT_WP" ? "st-conv" : "st-" + z.state.toLowerCase()}">${z.stateCN}（${z.state}）</span>
      </div>
      <div class="bar">
        <div class="fill" style="width:${wpPct}%"></div>
        <div class="captail" style="left:${100 - tailPct}%; width:${tailPct}%" title="容量之外的地址范围"></div>
        ${z.wpValid ? `<div class="wp" style="left:${wpPct}%" title="写指针 ${z.wp}"></div>` : ""}
        ${marks}
      </div>
      <div class="zone-meta">
        <span>写指针 ${z.wpValid ? fmt(z.wp) : "无效"} / 容量 ${fmt(z.capacity)}B</span>
        <span>${wpPct.toFixed(1)}% · 存活 ${fmt(z.liveBytes)}B</span>
      </div>
      <div class="files">${fileList}</div>
    </div>`;
  }).join("");
}

function renderChart(s) {
  const c = $("chart");
  const ctx = c.getContext("2d");
  const W = c.width, H = c.height, pad = 38;
  ctx.clearRect(0, 0, W, H);
  const samples = s.samples || [];
  if (samples.length < 2) {
    ctx.fillStyle = "#93a0b5";
    ctx.font = "14px sans-serif";
    ctx.fillText("等待采样数据……", pad, H / 2);
    return;
  }
  const maxY = Math.max(s.maxActive, ...samples.map((p) => Math.max(p.open, p.active))) + 1;
  const x = (i) => pad + (i / (samples.length - 1)) * (W - pad - 12);
  const y = (v) => H - pad - (v / maxY) * (H - pad - 16);

  // 网格与坐标
  ctx.strokeStyle = "#26314a"; ctx.fillStyle = "#93a0b5"; ctx.font = "11px sans-serif";
  for (let v = 0; v <= maxY; v++) {
    ctx.beginPath(); ctx.moveTo(pad, y(v)); ctx.lineTo(W - 12, y(v)); ctx.stroke();
    ctx.fillText(String(v), 12, y(v) + 4);
  }
  const drawLine = (key, color) => {
    ctx.strokeStyle = color; ctx.lineWidth = 2; ctx.beginPath();
    samples.forEach((p, i) => i ? ctx.lineTo(x(i), y(p[key])) : ctx.moveTo(x(i), y(p[key])));
    ctx.stroke();
  };
  drawLine("active", "#2fbf71");
  drawLine("open", "#f0b429");
  // 上限虚线
  ctx.setLineDash([5, 4]);
  ctx.strokeStyle = "#c0563f";
  ctx.beginPath(); ctx.moveTo(pad, y(s.maxActive)); ctx.lineTo(W - 12, y(s.maxActive)); ctx.stroke();
  ctx.strokeStyle = "#f0b429";
  ctx.beginPath(); ctx.moveTo(pad, y(s.maxOpen)); ctx.lineTo(W - 12, y(s.maxOpen)); ctx.stroke();
  ctx.setLineDash([]);
  ctx.fillStyle = "#93a0b5";
  ctx.fillText("采样点（随模拟推进）", W - 150, H - 12);
}

function renderReport(s) {
  const r = s.report;
  if (!r) {
    $("report").innerHTML = s.runError
      ? `<span class="bad">模拟出错：${s.runError}</span>`
      : (s.finished ? "（无报告）" : "模拟进行中……");
    return;
  }
  const lines = [];
  const add = (k, v, ok) => lines.push(`${k}: ${v}${ok === undefined ? "" : ok ? "  ✅" : "  ❌"}`);
  add("尾块策略", r.policy);
  add("规范命令对照", `${r.commandsChecked} 条（拒绝 ${r.rejectedCommands}，自动关闭 ${r.implicitCloses}）`);
  add("逐命令状态机分歧", r.mismatches.length, r.mismatches.length === 0);
  add("全量对账分歧", r.reconcile.length, r.reconcile.length === 0);
  add("索引/盘一致性差异", r.consistency.length, r.consistency.length === 0);
  add("逐字节读取校验", `抽查 ${r.bytesChecked}，不一致 ${r.bytesBad}`, r.bytesBad === 0);
  add("扫描件", `累计 ${r.totalPuts} / 存活 ${r.liveFiles}`);
  add("顺序区占用", `${r.seqUsed} / ${r.seqCapacity} 字节`);
  add("索引溢出", r.indexSpilled ? "是" : "否");
  add("空间浪费", `补零 ${r.waste.paddingWaste}B，拼包 ${r.waste.packingWaste}B，死数据 ${r.waste.deadBytes}B`);
  lines.push("");
  lines.push(r.ok ? "结论：✅ 全部通过——盘从未接受不合规写入，读回逐字节一致。"
                  : "结论：❌ 存在分歧。");
  $("report").innerHTML = lines.join("\n");
  $("report").className = "report " + (r.ok ? "ok" : "bad");
}

function renderDiffs(s) {
  const el = $("diffs");
  if (!s.diffs || s.diffs.length === 0) {
    el.innerHTML = `<span class="ok">索引与盘完全一致（无对账差异）</span>`;
    return;
  }
  el.innerHTML = `<span class="bad">检测到 ${s.diffs.length} 处索引/盘差异：</span><ul>` +
    s.diffs.map((d) => `<li>区域 ${d.zoneId}（${d.state || ""}）：${d.detail}</li>`).join("") + `</ul>`;
}

async function injectFault(kind) {
  const zone = $("faultZone").value;
  const r = await fetch(`/api/fault?zone=${encodeURIComponent(zone)}&kind=${kind}`, { method: "POST" });
  if (!r.ok) {
    $("status").textContent = "故障注入失败: " + (await r.text());
  }
  refresh();
}

let timer = null;
async function refresh() {
  try {
    const s = await getState();
    $("maxOpenLbl").textContent = s.maxOpen;
    $("maxActiveLbl").textContent = s.maxActive;
    $("status").textContent = s.running ? `模拟中 ${s.progress}/${s.totalEvents}`
      : s.finished ? "已完成" : "未开始";
    $("btnRun").disabled = s.running;
    renderMetrics(s);
    renderZones(s);
    renderChart(s);
    renderReport(s);
    renderDiffs(s);
  } catch (e) {
    $("status").textContent = "拉取状态失败: " + e;
  }
}

$("btnRun").onclick = async () => {
  await fetch("/api/run", { method: "POST" });
  refresh();
};
$("btnReset").onclick = async () => {
  await fetch("/api/reset", { method: "POST" });
  refresh();
};
$("btnRO").onclick = () => injectFault("readonly");
$("btnOff").onclick = () => injectFault("offline");

refresh();
timer = setInterval(refresh, 1000);
