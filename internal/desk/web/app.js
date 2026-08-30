// Front end for the public order flow. Two pages share this file: the order
// form (index.html) and the order status page (order.html).
"use strict";

const $ = (id) => document.getElementById(id);

/** getJSON performs a fetch and throws the server's message on failure. */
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
    /* a non-JSON body means an infrastructure error, handled below */
  }
  if (!res.ok) {
    throw new Error((body && body.error) || `Request failed (HTTP ${res.status}).`);
  }
  return body;
}

/** show puts a message in an element and reveals it; hide with null. */
function show(el, text) {
  if (!el) return;
  if (text) {
    el.textContent = text;
    el.classList.remove("hidden");
  } else {
    el.textContent = "";
    el.classList.add("hidden");
  }
}

/** fmtWhen renders an ISO timestamp in the reader's own locale. */
function fmtWhen(iso) {
  if (!iso) return "—";
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? "—" : d.toLocaleString();
}

/** trimZeros drops the trailing zeros from a fixed-decimal string. */
function trimZeros(s) {
  if (typeof s !== "string" || !s.includes(".")) return s;
  return s.replace(/0+$/, "").replace(/\.$/, "");
}

// ------------------------------------------------------------------ the form

function initForm() {
  const form = $("orderForm");
  const amount = $("ntmpi");
  const network = $("network");
  const submit = $("submitBtn");
  let desk = null;
  let quoteTimer = null;

  async function loadDesk() {
    try {
      desk = await api("/api/desk");
    } catch (err) {
      show($("formError"), err.message);
      submit.disabled = true;
      return;
    }

    $("rateV").textContent = `${trimZeros(desk.rate)} USDC per ${desk.symbol}`;
    $("spreadV").textContent = `${(desk.spread_bps / 100).toFixed(2)}%`;
    $("limitsV").textContent = `${desk.min_ntmpi} – ${desk.max_ntmpi} ${desk.symbol}`;
    $("ttlV").textContent = `${desk.quote_ttl_minutes} min`;
    if (desk.payout_hours) $("payoutHours").textContent = desk.payout_hours;

    const who = desk.operator_name || "This desk";
    const contact = desk.operator_contact ? ` · ${desk.operator_contact}` : "";
    $("operatorLine").textContent = `Operated by ${who}${contact}.`;

    network.innerHTML = "";
    for (const n of desk.networks || []) {
      const opt = document.createElement("option");
      opt.value = n.id;
      opt.textContent = n.label;
      opt.dataset.note = n.note || "";
      network.appendChild(opt);
    }
    updateNetworkHint();

    if (desk.paused) {
      show($("pausedBanner"), desk.paused_message || "The desk is not accepting new orders right now.");
      submit.disabled = true;
      for (const el of form.elements) el.disabled = true;
    }
  }

  function updateNetworkHint() {
    const opt = network.selectedOptions[0];
    const hint = $("networkHint");
    hint.textContent = opt && opt.dataset.note ? opt.dataset.note : " ";
    const evm = ["ethereum", "base", "arbitrum", "polygon"].includes(network.value);
    $("payout").placeholder = evm ? "0x…" : network.value === "noble" ? "noble1…" : "Solana address";
  }

  async function refreshQuote() {
    const box = $("quoteV");
    const small = $("quoteSmall");
    const raw = amount.value.trim();
    if (!raw) {
      box.textContent = "You receive —";
      small.textContent = "Enter an amount to see the payout.";
      return;
    }
    try {
      const q = await api(`/api/quote?ntmpi=${encodeURIComponent(raw)}`);
      box.textContent = `You receive ${trimZeros(q.usdc)} USDC`;
      small.textContent = `At ${trimZeros(q.rate)} USDC per ${desk ? desk.symbol : "NTMPI"}, less a ${(q.spread_bps / 100).toFixed(2)}% desk fee. Indicative until you start the order.`;
    } catch (err) {
      box.textContent = "You receive —";
      small.textContent = err.message;
    }
  }

  amount.addEventListener("input", () => {
    clearTimeout(quoteTimer);
    quoteTimer = setTimeout(refreshQuote, 300);
  });
  network.addEventListener("change", updateNetworkHint);

  form.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    show($("formError"), null);
    submit.disabled = true;
    $("busyHint").textContent = "Creating the order…";
    try {
      const order = await api("/api/orders", {
        method: "POST",
        body: JSON.stringify({
          ntmpi: amount.value.trim(),
          network: network.value,
          payout_address: $("payout").value.trim(),
          refund_address: $("refund").value.trim(),
          contact: $("contact").value.trim(),
          acknowledged: $("ack").checked,
        }),
      });
      window.location.href = `/order/${encodeURIComponent(order.code)}`;
    } catch (err) {
      show($("formError"), err.message);
      submit.disabled = false;
      $("busyHint").textContent = "";
    }
  });

  loadDesk();
}

// ----------------------------------------------------------- the status page

const PILL_CLASS = {
  awaiting_deposit: "pill-wait",
  confirmed: "pill-ok",
  review: "pill-review",
  paid: "pill-paid",
  expired: "pill-dead",
  cancelled: "pill-dead",
};

function stateNote(order) {
  switch (order.state) {
    case "awaiting_deposit":
      return "Send the NTMPI below, then paste your transaction hash so the desk can verify it.";
    case "confirmed":
      return `Your deposit is verified. ${order.payout_hours || "The USDC payout is sent by hand."}`;
    case "review":
      return "Your deposit arrived but did not match the order automatically. A human is looking at it.";
    case "paid":
      return "The USDC has been sent. The transaction reference is below.";
    case "expired":
      return "This quote expired before a deposit arrived. Nothing was sent, so nothing is at risk — start a new order for a current price.";
    case "cancelled":
      return "This order was cancelled.";
    default:
      return "";
  }
}

function initStatus() {
  const parts = window.location.pathname.split("/").filter(Boolean);
  const code = decodeURIComponent(parts[parts.length - 1] || "");
  let pollTimer = null;

  function render(order) {
    document.title = `${order.code} — NTMPI to USDC`;
    $("codeHeading").textContent = order.code;

    $("statusPanel").hidden = false;
    const pill = $("statePill");
    pill.textContent = order.state_label || order.state;
    pill.className = `pill ${PILL_CLASS[order.state] || ""}`;
    $("stateNote").textContent = stateNote(order);

    $("kQuoted").textContent = `${order.quoted_ntmpi} NTMPI`;
    $("kPayout").textContent = `${trimZeros(order.quoted_usdc)} USDC`;
    $("kRate").textContent = `${trimZeros(order.rate)} USDC per NTMPI`;
    $("kExpiry").textContent = fmtWhen(order.quote_expires_at);
    $("kPayoutAddr").textContent = `${order.payout_address} (${order.network})`;

    const awaiting = order.state === "awaiting_deposit";
    $("depositPanel").hidden = !awaiting;
    if (awaiting) {
      $("depAddr").textContent = order.deposit_address;
      $("depMemo").textContent = order.memo;
      $("depAmount").textContent = `${order.quoted_ntmpi} NTMPI`;
    }

    const settled = Boolean(order.deposit_tx);
    $("resultPanel").hidden = !settled;
    if (settled) {
      $("kReceived").textContent = order.received_ntmpi ? `${order.received_ntmpi} NTMPI` : "—";
      $("kTx").textContent = order.deposit_tx;
      $("kOwed").textContent = order.payable_usdc ? `${trimZeros(order.payable_usdc)} USDC` : "—";
      const hasRef = Boolean(order.payout_ref);
      $("kPaidRefLabel").hidden = !hasRef;
      $("kPaidRef").hidden = !hasRef;
      if (hasRef) $("kPaidRef").textContent = order.payout_ref;
      show($("reviewNote"), order.review_reason ? `Why this needs a check: ${order.review_reason}` : null);
    }

    $("contactLine").textContent = order.operator_contact
      ? `Questions about this order? Contact ${order.operator_contact} and quote ${order.code}.`
      : "";

    // Poll only while there is something to wait for.
    clearTimeout(pollTimer);
    if (order.state === "awaiting_deposit" || order.state === "confirmed") {
      pollTimer = setTimeout(load, 20000);
    }
  }

  async function load() {
    try {
      render(await api(`/api/orders/${encodeURIComponent(code)}`));
      show($("loadError"), null);
    } catch (err) {
      show($("loadError"), err.message);
    }
  }

  $("checkBtn").addEventListener("click", async () => {
    const btn = $("checkBtn");
    show($("checkError"), null);
    btn.disabled = true;
    $("checkHint").textContent = "Reading the Neutaro chain…";
    try {
      render(await api(`/api/orders/${encodeURIComponent(code)}/deposit`, {
        method: "POST",
        body: JSON.stringify({ tx_hash: $("txhash").value.trim() }),
      }));
      $("checkHint").textContent = "";
    } catch (err) {
      show($("checkError"), err.message);
      $("checkHint").textContent = "";
    } finally {
      btn.disabled = false;
    }
  });

  for (const btn of document.querySelectorAll("[data-copy]")) {
    btn.addEventListener("click", async () => {
      const text = $(btn.dataset.copy).textContent;
      try {
        await navigator.clipboard.writeText(text);
        const was = btn.textContent;
        btn.textContent = "Copied";
        setTimeout(() => { btn.textContent = was; }, 1200);
      } catch {
        // Clipboard access can be refused (insecure origin, permissions).
        // Selecting the text is a fine fallback.
        const range = document.createRange();
        range.selectNodeContents($(btn.dataset.copy));
        const sel = window.getSelection();
        sel.removeAllRanges();
        sel.addRange(range);
      }
    });
  }

  load();
}

if ($("orderForm")) initForm();
else if ($("codeHeading")) initStatus();
