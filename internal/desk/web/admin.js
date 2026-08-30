// Operator console: sign in, watch the queue, record manual USDC payouts.
"use strict";

const $ = (id) => document.getElementById(id);

async function api(path, options) {
  const res = await fetch(path, {
    credentials: "same-origin",
    headers: { "Content-Type": "application/json" },
    ...options,
  });
  let body = null;
  try {
    body = await res.json();
  } catch {
    /* handled below */
  }
  if (!res.ok) {
    const err = new Error((body && body.error) || `Request failed (HTTP ${res.status}).`);
    err.status = res.status;
    throw err;
  }
  return body;
}

function show(el, text, kind) {
  if (!el) return;
  el.className = `msg ${kind || "msg-bad"}`;
  if (text) {
    el.textContent = text;
    el.classList.remove("hidden");
  } else {
    el.textContent = "";
    el.classList.add("hidden");
  }
}

function fmtWhen(iso) {
  if (!iso) return "—";
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? "—" : d.toLocaleString();
}

function trimZeros(s) {
  if (typeof s !== "string" || !s.includes(".")) return s;
  return s.replace(/0+$/, "").replace(/\.$/, "");
}

const PILL_CLASS = {
  awaiting_deposit: "pill-wait",
  confirmed: "pill-ok",
  review: "pill-review",
  paid: "pill-paid",
  expired: "pill-dead",
  cancelled: "pill-dead",
};

let selected = null;
let refreshTimer = null;

// ------------------------------------------------------------------ sign in

async function signIn() {
  show($("loginError"), null);
  try {
    await api("/api/admin/login", {
      method: "POST",
      body: JSON.stringify({ token: $("token").value.trim() }),
    });
    $("token").value = "";
    enterConsole();
  } catch (err) {
    show($("loginError"), err.message);
  }
}

function enterConsole() {
  $("loginPanel").hidden = true;
  $("console").hidden = false;
  $("logoutBtn").hidden = false;
  loadHealth();
  refresh();
}

async function signOut() {
  try {
    await api("/api/admin/logout", { method: "POST", body: "{}" });
  } catch {
    /* signing out locally is enough either way */
  }
  clearTimeout(refreshTimer);
  window.location.reload();
}

// ------------------------------------------------------------------- health

async function loadHealth() {
  try {
    const h = await api("/api/admin/health");
    $("chainLine").textContent = h.ok
      ? `${h.chain_id} · height ${h.height}`
      : `${h.chain_id} · endpoint unreachable: ${h.error}`;
  } catch (err) {
    $("chainLine").textContent = `Chain status unavailable: ${err.message}`;
  }
}

// -------------------------------------------------------------------- list

async function refresh() {
  clearTimeout(refreshTimer);
  const state = $("stateFilter").value;
  const q = $("search").value.trim();
  try {
    const data = await api(`/api/admin/orders?state=${encodeURIComponent(state)}&q=${encodeURIComponent(q)}`);
    renderTotals(data.totals);
    renderSettings(data.settings);
    renderRows(data.orders || []);
    $("listHint").textContent = `${(data.orders || []).length} shown`;
  } catch (err) {
    if (err.status === 401) {
      $("console").hidden = true;
      $("loginPanel").hidden = false;
      $("logoutBtn").hidden = true;
      return;
    }
    $("listHint").textContent = err.message;
  }
  // A desk is a slow-moving thing; a refresh every half minute is plenty.
  refreshTimer = setTimeout(refresh, 30000);
}

function renderTotals(t) {
  if (!t) return;
  $("tPayout").textContent = t.awaiting_payout;
  $("tOwed").textContent = `${trimZeros(t.owed_usdc)} USDC`;
  $("tReview").textContent = t.in_review;
  $("tWaiting").textContent = t.awaiting_deposit;
  $("tPaid").textContent = `${trimZeros(t.paid_usdc)} USDC`;
  $("tBought").textContent = `${t.bought_ntmpi} NTMPI`;
}

let settingsLoaded = false;
function renderSettings(s) {
  if (!s) return;
  $("depositLine").textContent = `Deposit address: ${s.deposit_address}`;
  // Only seed the inputs once, so a background refresh cannot overwrite a
  // value the operator is halfway through typing.
  if (settingsLoaded) return;
  $("rate").value = s.rate;
  $("spread").value = String(s.spread_bps);
  $("paused").value = s.paused ? "true" : "false";
  settingsLoaded = true;
}

function renderRows(orders) {
  const tbody = $("rows");
  tbody.innerHTML = "";
  for (const o of orders) {
    const tr = document.createElement("tr");
    tr.className = "clickable";
    tr.tabIndex = 0;

    const cells = [
      ["mono", o.code],
      [null, null, o],
      ["num", o.received_ntmpi_display && o.received_ntmpi_display !== "0" ? o.received_ntmpi_display : o.quoted_ntmpi_display],
      ["num", trimZeros(o.payable_usdc_display !== "0.000000" ? o.payable_usdc_display : o.quoted_usdc_display)],
      [null, o.payout_network],
      ["mono", o.payout_address],
      [null, fmtWhen(o.created_at)],
    ];
    for (const [cls, text, stateOrder] of cells) {
      const td = document.createElement("td");
      if (stateOrder) {
        const pill = document.createElement("span");
        pill.className = `pill ${PILL_CLASS[stateOrder.state] || ""}`;
        pill.textContent = stateOrder.state_label || stateOrder.state;
        td.appendChild(pill);
      } else {
        if (cls) td.className = cls;
        td.textContent = text || "—";
      }
      tr.appendChild(td);
    }
    const open = () => select(o);
    tr.addEventListener("click", open);
    tr.addEventListener("keydown", (ev) => {
      if (ev.key === "Enter" || ev.key === " ") {
        ev.preventDefault();
        open();
      }
    });
    tbody.appendChild(tr);
  }
}

// ------------------------------------------------------------------- detail

function select(o) {
  selected = o;
  $("detailPanel").hidden = false;
  $("dCode").textContent = o.code;
  const pill = $("dPill");
  pill.textContent = o.state_label || o.state;
  pill.className = `pill ${PILL_CLASS[o.state] || ""}`;

  $("dReceived").textContent = o.received_ntmpi_display && o.received_ntmpi_display !== "0"
    ? `${o.received_ntmpi_display} NTMPI`
    : `nothing yet (quoted ${o.quoted_ntmpi_display})`;
  $("dPayable").textContent = `${trimZeros(o.payable_usdc_display)} USDC`;
  $("dTo").textContent = `${o.payout_address} (${o.payout_network})`;
  $("dTx").textContent = o.deposit ? o.deposit.hash : "—";
  $("dFrom").textContent = o.deposit ? o.deposit.sender || "—" : "—";
  $("dRefund").textContent = o.refund_to || "—";
  $("dContact").textContent = o.contact || "—";
  $("dQuote").textContent = `${trimZeros(o.rate)} USDC/NTMPI · ${o.spread_bps} bps · expires ${fmtWhen(o.quote_expires_at)}`;

  show($("dReview"), o.review_reason || null, "msg-warn");
  $("dTxInput").value = o.deposit ? o.deposit.hash : "";
  $("dRef").value = o.payout_ref || "";
  $("dNote").value = "";
  show($("dMsg"), null);

  const notes = $("dNotes");
  notes.innerHTML = "";
  for (const n of o.notes || []) {
    const li = document.createElement("li");
    const when = document.createElement("span");
    when.className = "when";
    when.textContent = fmtWhen(n.at);
    li.appendChild(when);
    li.appendChild(document.createTextNode(n.text));
    notes.appendChild(li);
  }

  $("paidBtn").disabled = !(o.state === "confirmed" || o.state === "review");
  $("cancelBtn").disabled = o.state === "paid" || o.state === "cancelled";
  $("detailPanel").scrollIntoView({ behavior: "smooth", block: "nearest" });
}

/** act runs an operator action against the selected order. */
async function act(path, body, confirmText) {
  if (!selected) return;
  if (confirmText && !window.confirm(confirmText)) return;
  show($("dMsg"), null);
  try {
    const updated = await api(`/api/admin/orders/${encodeURIComponent(selected.code)}/${path}`, {
      method: "POST",
      body: JSON.stringify(body),
    });
    select(updated);
    show($("dMsg"), "Done.", "msg-ok");
    refresh();
  } catch (err) {
    show($("dMsg"), err.message);
  }
}

// ------------------------------------------------------------------- wiring

$("loginBtn").addEventListener("click", signIn);
$("token").addEventListener("keydown", (ev) => {
  if (ev.key === "Enter") signIn();
});
$("logoutBtn").addEventListener("click", signOut);
$("refreshBtn").addEventListener("click", refresh);
$("stateFilter").addEventListener("change", refresh);
$("search").addEventListener("keydown", (ev) => {
  if (ev.key === "Enter") refresh();
});

$("saveSettings").addEventListener("click", async () => {
  show($("setMsg"), null);
  const spread = Number.parseInt($("spread").value.trim(), 10);
  if (!Number.isInteger(spread)) {
    show($("setMsg"), "The desk fee must be a whole number of basis points.");
    return;
  }
  try {
    const out = await api("/api/admin/settings", {
      method: "POST",
      body: JSON.stringify({
        rate: $("rate").value.trim(),
        spread_bps: spread,
        paused: $("paused").value === "true",
      }),
    });
    show($("setMsg"), out.warning || "Settings saved.", out.warning ? "msg-warn" : "msg-ok");
    refresh();
  } catch (err) {
    show($("setMsg"), err.message);
  }
});

$("recheckBtn").addEventListener("click", () => act("recheck", { tx_hash: $("dTxInput").value.trim() }));
$("noteBtn").addEventListener("click", () => act("note", { note: $("dNote").value.trim() }));
$("paidBtn").addEventListener("click", () => {
  const ref = $("dRef").value.trim();
  if (!ref) {
    show($("dMsg"), "Paste the USDC transaction hash you sent before marking this paid.");
    return;
  }
  const amount = selected ? trimZeros(selected.payable_usdc_display) : "";
  act(
    "paid",
    { ref, note: $("dNote").value.trim() },
    `Confirm you have already sent ${amount} USDC on ${selected.payout_network} to ${selected.payout_address}.`
  );
});
$("cancelBtn").addEventListener("click", () =>
  act("cancel", { reason: $("dNote").value.trim() }, "Cancel this order without paying?")
);

// A live session cookie means the console can open straight into the queue.
api("/api/admin/orders?state=confirmed")
  .then(enterConsole)
  .catch(() => {
    /* not signed in — the login panel is already showing */
  });
