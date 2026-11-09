"use strict";

// Settings page. It uses api(), csrf, $ and confirmDialog() from app.js.
// Every value from the server is shown with textContent or as an input
// value, never as HTML.

(() => {
  const el = (tag, attrs, ...kids) => {
    const e = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs || {})) {
      if (k === "class") e.className = v;
      else if (k === "text") e.textContent = v;
      else if (k.startsWith("on")) e.addEventListener(k.slice(2), v);
      else if (v === true) e.setAttribute(k, "");
      else if (v !== false && v !== null && v !== undefined) e.setAttribute(k, v);
    }
    for (const k of kids) if (k !== null && k !== undefined) e.append(k);
    return e;
  };
  const field = (label, input, hint) => el("label", { class: "s-field" }, el("span", { text: label }), input, hint ? el("small", { class: "hint", text: hint }) : null);
  const pwInput = (id) => el("input", { id, type: "password", autocomplete: "current-password", placeholder: "Current password" });
  const msg = (id) => el("p", { id, class: "s-msg", role: "status" });
  const setMsg = (id, text, bad) => { const m = $(id); m.textContent = text || ""; m.classList.toggle("error", !!bad); };
  const val = (id) => $(id).value;
  const list = (s) => s.split(/[\s,]+/).map((x) => x.trim()).filter(Boolean);

  let data = null;
  let pendingTimer = null;
  let pendingShown = null;

  const page = el("section", { id: "settings", class: "settings", hidden: true });
  const body = el("div", { class: "s-body" });
  page.append(
    el("header", { class: "s-head" }, el("h2", { text: "Settings" }), el("button", { id: "s-close", text: "Close", onclick: () => show(false) })),
    el("div", { id: "s-pending", class: "s-banner", hidden: true }),
    body,
  );
  $("app").append(page);

  const pwChip = el("span", { id: "chip-sshpw", class: "chip bad", title: "SSH accepts passwords. Settings > Security turns it off.", hidden: true, text: "SSH password login ON" });
  const chips = document.querySelector(".bar .chips");
  if (chips) chips.prepend(pwChip);

  function show(on) {
    page.hidden = !on;
    $("settings-open").classList.toggle("active", on);
    if (on) load();
  }

  const openBtn = $("settings-open");
  if (openBtn) openBtn.addEventListener("click", () => show(page.hidden));

  async function load() {
    try {
      data = await api("GET", "/api/settings");
    } catch (e) {
      body.replaceChildren(el("p", { class: "error", text: "Could not load the settings: " + e.message }));
      return;
    }
    render();
  }

  function section(title, ...kids) {
    return el("section", { class: "s-sec" }, el("h3", { text: title }), ...kids);
  }

  function danger(summary, ...kids) {
    return el("details", { class: "s-danger" }, el("summary", { text: summary }), ...kids);
  }

  function render() {
    const s = data.settings;
    const n = s.network;
    body.replaceChildren(
      networkSection(n),
      wifiSection(s),
      securitySection(s),
      deviceSection(s.device || {}),
      advancedSection(s.advanced || {}),
      updateSection(),
      systemSection(),
    );
    if (data.errors && data.errors.length) body.prepend(el("p", { class: "error", text: data.errors.join("; ") }));
    applyIndicators();
  }

  function applyIndicators() {
    if (!data) return;
    pwChip.hidden = !(data.settings.ssh && data.settings.ssh.password_login);
    showPending(data.pending);
  }

  /* Network */

  function networkSection(n) {
    const isStatic = n.mode === "static";
    const staticBox = el("div", { id: "s-net-static", hidden: !isStatic },
      field("Address", el("input", { id: "s-net-addr", value: n.address || "", placeholder: "192.168.1.50", spellcheck: "false" })),
      field("Prefix length", el("input", { id: "s-net-prefix", type: "number", min: "1", max: "32", value: n.prefix || 24 })),
      field("Gateway", el("input", { id: "s-net-gw", value: n.gateway || "", placeholder: "192.168.1.1", spellcheck: "false" })),
    );
    const mode = el("select", { id: "s-net-mode", onchange: () => { staticBox.hidden = val("s-net-mode") !== "static"; } },
      el("option", { value: "dhcp", text: "DHCP (recommended)" }), el("option", { value: "static", text: "Static address" }));
    mode.value = n.mode;
    return section("Network",
      el("p", { class: "hint", text: "A change takes effect at once. Then you have a short time to open the box at its new address and keep the change; otherwise it goes back to the old settings by itself." }),
      field("Host name", el("input", { id: "s-net-host", value: n.hostname || "", placeholder: "blikvm", spellcheck: "false" }), "Letters, digits and '-'."),
      field("Wired network (eth0)", mode),
      staticBox,
      field("DNS servers", el("input", { id: "s-net-dns", value: (n.dns || []).join(", "), placeholder: "from DHCP", spellcheck: "false" }), "Up to 3 IP addresses. Empty uses the servers from DHCP."),
      field("NTP servers", el("input", { id: "s-net-ntp", value: (n.ntp || []).join(", "), placeholder: "pool.ntp.org", spellcheck: "false" }), "Up to 4 names or addresses. Empty uses pool.ntp.org."),
      field("Time to confirm (seconds)", el("input", { id: "s-net-timeout", type: "number", min: String(data.confirm_min), max: String(data.confirm_max), value: String(data.confirm_default) })),
      el("div", { class: "row" }, el("button", { id: "s-net-apply", text: "Apply network settings", onclick: applyNetwork })),
      msg("s-net-msg"),
    );
  }

  async function applyNetwork() {
    const net = { hostname: val("s-net-host").trim(), mode: val("s-net-mode"), dns: list(val("s-net-dns")), ntp: list(val("s-net-ntp")) };
    if (net.mode === "static") {
      net.address = val("s-net-addr").trim();
      net.prefix = Number(val("s-net-prefix"));
      const gw = val("s-net-gw").trim();
      if (gw) net.gateway = gw;
    }
    const timeout = Number(val("s-net-timeout"));
    if (!await confirmDialog(`Apply the new network settings? If you do not keep them within ${timeout} seconds from the new address, the box goes back to the current settings.`)) return;
    setMsg("s-net-msg", "Applying...");
    try {
      const p = await api("PUT", "/api/settings/network", { network: net, timeout });
      setMsg("s-net-msg", "");
      data.pending = p;
      showPending(p);
    } catch (e) {
      setMsg("s-net-msg", e.message, true);
    }
  }

  function newURL(p) {
    const n = p.next;
    let host = location.hostname;
    if (n.mode === "static" && n.address) host = n.address;
    else if (n.hostname && n.hostname !== (p.previous && p.previous.hostname)) host = n.hostname + ".local";
    return `https://${host}${location.port ? ":" + location.port : ""}/`;
  }

  // showPending shows the banner of a pending network change. It opens the
  // Settings page once per change, not at every refresh, so the page
  // stays closed when the user closes it.
  function showPending(p) {
    const b = $("s-pending");
    clearInterval(pendingTimer);
    if (!p) { b.hidden = true; pendingShown = null; return; }
    const fresh = pendingShown !== p.deadline;
    pendingShown = p.deadline;
    const url = newURL(p);
    const left = el("b");
    const tick = () => {
      const s = Math.max(0, Math.round((new Date(p.deadline) - Date.now()) / 1000));
      left.textContent = `${s} s`;
      if (s === 0) { clearInterval(pendingTimer); setTimeout(refreshPending, 3000); }
    };
    b.replaceChildren(
      el("p", {}, "A network change is waiting. It goes back to the old settings in ", left, " unless you keep it."),
      el("p", {}, "If this page stops working, open ", el("a", { href: url, text: url }), " (log in again there) and press Keep."),
      el("div", { class: "row" },
        el("button", { text: "Keep the new settings", onclick: keepNetwork }),
        el("button", { text: "Revert now", onclick: revertNetwork }),
      ),
      msg("s-pending-msg"),
    );
    b.hidden = false;
    if (fresh) page.hidden = false;
    tick();
    pendingTimer = setInterval(tick, 1000);
  }

  async function keepNetwork() {
    try {
      await api("POST", "/api/settings/network/confirm", {});
      data.pending = null;
      showPending(null);
      load();
    } catch (e) {
      setMsg("s-pending-msg", e.message, true);
    }
  }

  async function revertNetwork() {
    try {
      await api("POST", "/api/settings/network/revert", {});
    } catch (e) {
      setMsg("s-pending-msg", e.message, true);
      return;
    }
    data.pending = null;
    showPending(null);
    load();
  }

  async function refreshPending() {
    if (!csrf) return;
    try {
      const d = await api("GET", "/api/settings");
      if (!data || !page.hidden) data = d;
      pwChip.hidden = !(d.settings.ssh && d.settings.ssh.password_login);
      showPending(d.pending);
    } catch (_) { /* not logged in or offline */ }
  }

  /* Wi-Fi and region */

  function wifiSection(s) {
    const w = s.wifi || {};
    const sec = el("select", { id: "s-wifi-sec" },
      el("option", { value: "wpa2-wpa3", text: "WPA2 or WPA3 (recommended)" }),
      el("option", { value: "wpa3", text: "WPA3 only" }),
      el("option", { value: "wpa2", text: "WPA2 only" }),
      el("option", { value: "open", text: "Open (no password, not recommended)" }));
    sec.value = w.security || "wpa2-wpa3";
    const region = el("select", { id: "s-region" }, el("option", { value: "", text: "Not set (world, 00)" }));
    for (const r of data.regions) region.append(el("option", { value: r, text: r === "00" ? "00 (world)" : r }));
    region.value = s.region || "";
    return section("Wi-Fi",
      el("label", { class: "s-check" }, el("input", { id: "s-wifi-on", type: "checkbox", checked: !!w.enabled }), "Use Wi-Fi (wlan0, DHCP)"),
      field("Network name (SSID)", el("input", { id: "s-wifi-ssid", value: w.ssid || "", maxlength: "32", spellcheck: "false" })),
      field("Security", sec),
      field("Passphrase", el("input", { id: "s-wifi-pass", type: "password", autocomplete: "new-password", placeholder: data.wifi_has_passphrase ? "unchanged" : "8 to 63 characters" })),
      el("label", { class: "s-check" }, el("input", { id: "s-wifi-hidden", type: "checkbox", checked: !!w.hidden }), "The network is hidden"),
      el("p", { class: "hint", text: `Template: ${data.wifi_template}.` }),
      el("div", { class: "row" }, el("button", { text: "Save Wi-Fi", onclick: saveWiFi })),
      msg("s-wifi-msg"),
      field("Regulatory region", region, "The country you use the box in. It sets the allowed Wi-Fi channels and power."),
      el("div", { class: "row" }, el("button", { text: "Save region", onclick: saveRegion })),
      msg("s-region-msg"),
    );
  }

  async function saveWiFi() {
    const req = { wifi: { enabled: $("s-wifi-on").checked, ssid: val("s-wifi-ssid"), security: val("s-wifi-sec"), hidden: $("s-wifi-hidden").checked } };
    if (val("s-wifi-pass") !== "") req.passphrase = val("s-wifi-pass");
    try {
      await api("PUT", "/api/settings/wifi", req);
      setMsg("s-wifi-msg", "Saved. Wi-Fi restarts with the new settings.");
      $("s-wifi-pass").value = "";
      data.wifi_has_passphrase = data.wifi_has_passphrase || !!req.passphrase;
    } catch (e) {
      setMsg("s-wifi-msg", e.message, true);
    }
  }

  async function saveRegion() {
    try {
      await api("PUT", "/api/settings/region", { region: val("s-region") });
      setMsg("s-region-msg", "Saved.");
    } catch (e) {
      setMsg("s-region-msg", e.message, true);
    }
  }

  /* Security */

  function securitySection(s) {
    const keys = el("tbody");
    for (const k of data.ssh_keys) {
      keys.append(el("tr", {},
        el("td", { text: k.type + (k.bits ? ` (${k.bits})` : "") }),
        el("td", { class: "mono", text: k.fingerprint }),
        el("td", { text: k.comment || "" }),
        el("td", {}, el("button", { class: "danger", text: "Remove", onclick: () => removeKey(k) })),
      ));
    }
    if (!data.ssh_keys.length) keys.append(el("tr", {}, el("td", { colspan: "4", class: "hint", text: "No SSH keys. You can also put an authorized_keys file on the boot partition of the SD card; it is imported at the next boot." })));
    const ssh = s.ssh || {};
    const sshMode = ssh.disabled ? "off" : ssh.password_login ? "password" : "keys";
    const tls = data.tls;
    return section("Security",
      el("h4", { text: "Password" }),
      el("p", { class: "hint", text: `This is the password of the ${data.admin_user} account: the web UI, the serial console and sudo all use it.` }),
      field("Current password", pwInput("s-pw-cur")),
      field("New password", el("input", { id: "s-pw-new", type: "password", autocomplete: "new-password" }), "At least 8 characters."),
      field("Repeat the new password", el("input", { id: "s-pw-new2", type: "password", autocomplete: "new-password" })),
      el("div", { class: "row" }, el("button", { text: "Change password", onclick: changePassword })),
      msg("s-pw-msg"),

      el("h4", { id: "s-keys", text: "SSH keys" }),
      el("p", { class: "hint", text: "Key login is the safe way to use SSH. Paste a public key (for example the content of ~/.ssh/id_ed25519.pub)." }),
      el("table", { class: "s-table" }, el("thead", {}, el("tr", {}, el("th", { text: "Type" }), el("th", { text: "Fingerprint" }), el("th", { text: "Comment" }), el("th"))), keys),
      field("Public key", el("textarea", { id: "s-key-new", rows: "3", spellcheck: "false", placeholder: "ssh-ed25519 AAAA... you@laptop" })),
      field("Current password", pwInput("s-key-pw")),
      el("div", { class: "row" }, el("button", { text: "Add key", onclick: addKey })),
      msg("s-key-msg"),

      el("h4", { text: "HTTPS certificate" }),
      tls ? el("p", { class: "hint", text: `${tls.source === "self-signed" ? "Self-signed" : tls.source === "custom" ? "Uploaded" : "From the configuration"}: ${tls.subject}, valid until ${new Date(tls.not_after).toLocaleDateString()}. SHA-256 ${tls.sha256}` }) : null,
      tls && tls.warnings ? el("p", { class: "hint", text: tls.warnings.join(" ") }) : null,
      danger("Use my own certificate",
        el("p", { class: "hint", text: "Only upload a certificate if you know you need it. A wrong certificate can make browsers refuse the page; you can always go back to the self-signed one here or with a factory reset." }),
        field("Certificate (PEM, with the chain)", el("input", { id: "s-tls-cert", type: "file", accept: ".pem,.crt,.cer" })),
        field("Private key (PEM)", el("input", { id: "s-tls-key", type: "file", accept: ".pem,.key" })),
        field("Current password", pwInput("s-tls-pw")),
        el("div", { class: "row" },
          el("button", { text: "Upload certificate", onclick: uploadTLS }),
          tls && tls.source === "custom" ? el("button", { text: "Go back to self-signed", onclick: resetTLS }) : null),
        msg("s-tls-msg"),
      ),

      el("h4", { text: "SSH server" }),
      el("p", { class: "hint", text: sshMode === "keys" ? "SSH is on and accepts keys only. This is the recommended setting." : sshMode === "password" ? "SSH accepts passwords. Anyone on the network can try to guess the password. Add a key and switch back to keys only." : "SSH is off for the network. It listens on the box itself only." }),
      danger("Change how SSH works",
        el("p", { class: "hint" }, "Keys only is the safe choice. Before you allow passwords, consider ", el("a", { href: "#s-keys", text: "adding an SSH key" }), " instead."),
        radio("s-ssh", "keys", "On, keys only (recommended)", sshMode),
        radio("s-ssh", "password", "On, keys or password: password guessing becomes possible. sshd slows down repeated failures, but a weak password can still be found.", sshMode),
        radio("s-ssh", "off", "Off: no SSH from the network. You then need the web UI or the serial console to get in.", sshMode),
        field("Current password", pwInput("s-ssh-pw")),
        el("div", { class: "row" }, el("button", { class: "danger", text: "Change SSH", onclick: saveSSH })),
        msg("s-ssh-msg"),
      ),
    );
  }

  function radio(name, value, label, cur) {
    return el("label", { class: "s-check" }, el("input", { type: "radio", name, value, checked: value === cur }), label);
  }

  async function changePassword() {
    try {
      const d = await api("POST", "/api/settings/password", { current_password: val("s-pw-cur"), new_password: val("s-pw-new"), confirm: val("s-pw-new2") });
      csrf = d.csrf;
      for (const id of ["s-pw-cur", "s-pw-new", "s-pw-new2"]) $(id).value = "";
      setMsg("s-pw-msg", "Password changed. Other sessions are logged out.");
    } catch (e) {
      setMsg("s-pw-msg", e.message, true);
    }
  }

  async function addKey() {
    try {
      await api("POST", "/api/settings/ssh/keys", { key: val("s-key-new").trim(), current_password: val("s-key-pw") });
      await load();
      setMsg("s-key-msg", "Key added.");
    } catch (e) {
      setMsg("s-key-msg", e.message, true);
    }
  }

  async function removeKey(k) {
    const pw = val("s-key-pw");
    if (!pw) { setMsg("s-key-msg", "Enter the current password below first.", true); return; }
    if (!await confirmDialog(`Remove the SSH key ${k.fingerprint}${k.comment ? " (" + k.comment + ")" : ""}?`)) return;
    try {
      await api("POST", "/api/settings/ssh/keys/remove", { fingerprint: k.fingerprint, current_password: pw });
      await load();
      setMsg("s-key-msg", "Key removed.");
    } catch (e) {
      setMsg("s-key-msg", e.message, true);
    }
  }

  async function uploadTLS() {
    const c = $("s-tls-cert").files[0];
    const k = $("s-tls-key").files[0];
    if (!c || !k) { setMsg("s-tls-msg", "Choose both files.", true); return; }
    if (!await confirmDialog("Install this certificate? The browser may show a warning or refuse the page if it does not trust it.")) return;
    try {
      const d = await api("PUT", "/api/settings/tls", { cert: await c.text(), key: await k.text(), current_password: val("s-tls-pw") });
      setMsg("s-tls-msg", `Installed: ${d.subject}. New connections use it now.`);
    } catch (e) {
      setMsg("s-tls-msg", e.message, true);
    }
  }

  async function resetTLS() {
    try {
      await api("POST", "/api/settings/tls/reset", { current_password: val("s-tls-pw") });
      setMsg("s-tls-msg", "Back to the self-signed certificate.");
    } catch (e) {
      setMsg("s-tls-msg", e.message, true);
    }
  }

  async function saveSSH() {
    const c = document.querySelector("input[name=s-ssh]:checked");
    const mode = c ? c.value : "keys";
    if (mode !== "keys") {
      const text = mode === "password"
        ? "Allow SSH logins with the password? Anyone who can reach the box can then try to guess it. Keys are safer."
        : "Turn SSH off for the network? You can turn it back on here.";
      if (!await confirmDialog(text)) return;
    }
    try {
      await api("PUT", "/api/settings/ssh", { ssh: { disabled: mode === "off", password_login: mode === "password" }, current_password: val("s-ssh-pw") });
      await load();
      setMsg("s-ssh-msg", "SSH restarted with the new setting.");
    } catch (e) {
      setMsg("s-ssh-msg", e.message, true);
    }
  }

  /* Device */

  function deviceSection(d) {
    const hex = (v) => (v === undefined || v === null ? "" : v.toString(16).padStart(4, "0"));
    const tri = (id, v, on, off) => {
      const s = el("select", { id }, el("option", { value: "", text: "Default" }), el("option", { value: "1", text: on }), el("option", { value: "0", text: off }));
      s.value = v === undefined || v === null ? "" : v ? "1" : "0";
      return s;
    };
    const atx = el("select", { id: "s-dev-atx" }, el("option", { value: "", text: "Default" }), el("option", { value: "enabled", text: "On" }), el("option", { value: "dry-run", text: "Dry run (log only)" }), el("option", { value: "disabled", text: "Off" }));
    atx.value = d.atx || "";
    const layout = el("select", { id: "s-dev-layout" }, el("option", { value: "", text: "Default" }));
    api("GET", "/api/hid/layouts").then((r) => {
      for (const l of r.layouts || []) layout.append(el("option", { value: l.id, text: l.name }));
      layout.value = d.paste_layout || "";
    }).catch(() => {});
    return section("Device",
      el("p", { class: "hint", text: "Saving restarts blikvmd; the page reconnects by itself. USB changes also reconnect the keyboard and mouse on the host." }),
      field("Front screen turns off after (seconds)", el("input", { id: "s-dev-timeout", type: "number", min: "0", max: "86400", value: d.screen_timeout ?? "", placeholder: "default" }), "0 keeps it on."),
      field("Front screen brightness (%)", el("input", { id: "s-dev-bright", type: "number", min: "5", max: "100", value: d.screen_brightness ?? "", placeholder: "default" })),
      field("Front screen at start", tri("s-dev-on", d.screen_on, "On", "Off")),
      field("Relative mouse", tri("s-dev-rel", d.relative_mouse, "On", "Off"), "For hosts that do not handle an absolute pointer, such as some BIOS screens."),
      field("USB vendor ID (hex)", el("input", { id: "s-dev-vid", value: hex(d.vendor_id), placeholder: "1d6b", maxlength: "4", spellcheck: "false" })),
      field("USB product ID (hex)", el("input", { id: "s-dev-pid", value: hex(d.product_id), placeholder: "0104", maxlength: "4", spellcheck: "false" })),
      field("ATX power control", atx),
      field("Host keyboard layout for paste", layout, "The layout the host is set to. Paste uses it to type each character; live typing does not depend on it."),
      field("Wake the host from sleep", tri("s-dev-wake", d.remote_wakeup, "On", "Off"), "A key press or click wakes a sleeping host, like a real keyboard. The host must allow USB wakeup."),
      field("HDMI audio", tri("s-dev-audio", d.audio_enabled, "On", "Off"), "Off removes audio for everyone. To mute only your own browser, use the speaker button in the top bar."),
      field("Audio bit rate (kbit/s)", el("input", { id: "s-dev-abr", type: "number", min: "6", max: "510", value: d.audio_bitrate ?? "", placeholder: "128" }), "6 to 510. Higher sounds better and uses more of the network."),
      el("div", { class: "row" }, el("button", { text: "Save device settings", onclick: saveDevice })),
      msg("s-dev-msg"),
    );
  }

  async function saveDevice() {
    const d = {};
    const num = (id, key) => { const v = val(id).trim(); if (v !== "") d[key] = Number(v); };
    const hexv = (id, key) => {
      const v = val(id).trim();
      if (v === "") return true;
      if (!/^[0-9a-fA-F]{1,4}$/.test(v)) return false;
      d[key] = parseInt(v, 16);
      return true;
    };
    const tri = (id, key) => { const v = val(id); if (v !== "") d[key] = v === "1"; };
    num("s-dev-timeout", "screen_timeout");
    num("s-dev-bright", "screen_brightness");
    tri("s-dev-on", "screen_on");
    tri("s-dev-rel", "relative_mouse");
    if (!hexv("s-dev-vid", "vendor_id") || !hexv("s-dev-pid", "product_id")) { setMsg("s-dev-msg", "USB IDs are 1 to 4 hex digits.", true); return; }
    if (val("s-dev-atx")) d.atx = val("s-dev-atx");
    if (val("s-dev-layout")) d.paste_layout = val("s-dev-layout");
    tri("s-dev-wake", "remote_wakeup");
    tri("s-dev-audio", "audio_enabled");
    num("s-dev-abr", "audio_bitrate");
    if (!await confirmDialog("Save the device settings and restart blikvmd?")) return;
    try {
      await api("PUT", "/api/settings/device", { device: d });
      setMsg("s-dev-msg", "Saved. blikvmd restarts now.");
    } catch (e) {
      setMsg("s-dev-msg", e.message, true);
    }
  }

  /* Advanced */

  function advancedSection(a) {
    const num = (id, v, min, max, placeholder) => el("input", { id, type: "number", min, max, value: v ?? "", placeholder });
    return section("Advanced",
      el("p", { class: "hint", text: "Most boxes never need these. Leave a field empty to use the default. Saving restarts blikvmd." }),
      field("Audio encoder effort (0 to 10)", num("s-adv-cx", a.audio_complexity, "0", "10", "10"), "Lower uses less CPU and sounds a little worse."),
      field("H.264 latency guard (ms)", num("s-adv-ft", a.frame_transfer_ms, "0", "1000", "8"),
        "Longest time one frame may take on the network. Higher gives a sharper moving picture and more delay. 0 turns the guard off, which can add a lot of delay on a slow link."),
      field("Capture rate (frames a second)", num("s-adv-fps", a.capture_fps, "0", "240", "0"), "The rate asked of the capture chip. 0 uses the highest it offers, which gives the freshest picture."),
      field("HTTPS port", num("s-adv-https", a.https_port, "1", "65535", "443"), "Warning: the web page moves to this port. Write it down: you need it to open the page again."),
      field("HTTP redirect port", num("s-adv-http", a.http_port, "0", "65535", "80"), "Plain HTTP on this port only sends the browser to HTTPS. 0 turns it off."),
      field("WebRTC UDP port", num("s-adv-udp", a.webrtc_udp_port, "0", "65535", "0"), "0 uses a new random port for each viewer. Set a fixed port only when a firewall between you and the box needs one."),
      el("div", { class: "row" }, el("button", { text: "Save advanced settings", onclick: saveAdvanced })),
      msg("s-adv-msg"),
    );
  }

  async function saveAdvanced() {
    const a = {};
    const keys = { "s-adv-cx": "audio_complexity", "s-adv-ft": "frame_transfer_ms", "s-adv-fps": "capture_fps", "s-adv-https": "https_port", "s-adv-http": "http_port", "s-adv-udp": "webrtc_udp_port" };
    for (const [id, key] of Object.entries(keys)) {
      const v = val(id).trim();
      if (v === "") continue;
      if (!/^\d+$/.test(v)) { setMsg("s-adv-msg", "Use whole numbers only.", true); return; }
      a[key] = Number(v);
    }
    const old = (data.settings.advanced || {}).https_port || 443;
    const port = a.https_port || 443;
    let text = "Save the advanced settings and restart blikvmd?";
    if (port !== old) text = `Move the web page to port ${port}? After the restart, open https://${location.hostname}${port === 443 ? "" : ":" + port}/ . This page stops working.`;
    if (!await confirmDialog(text)) return;
    try {
      await api("PUT", "/api/settings/advanced", { advanced: a });
      if (port !== old) {
        const url = `https://${location.hostname}${port === 443 ? "" : ":" + port}/`;
        setMsg("s-adv-msg", `Saved. blikvmd restarts now. Open ${url}`);
      } else {
        setMsg("s-adv-msg", "Saved. blikvmd restarts now.");
      }
    } catch (e) {
      setMsg("s-adv-msg", e.message, true);
    }
  }

  /* Updates */

  function updateSection() {
    return section("Software update",
      el("p", { class: "hint", text: `Running ${status && status.version ? status.version : "?"}. Upload an update bundle (update.tar from the build). It is checked, written to the spare slot, and the box reboots into it. If the new system does not come up healthy, the box goes back to this one by itself.` }),
      el("p", { class: "hint", text: "Bundles are not signed: only install bundles you built or trust." }),
      field("Update bundle (.tar)", el("input", { id: "s-upd-file", type: "file", accept: ".tar" })),
      field("Current password", pwInput("s-upd-pw")),
      el("div", { class: "row" }, el("button", { class: "danger", text: "Install update", onclick: installUpdate }), el("progress", { id: "s-upd-prog", max: "1", value: "0", hidden: true })),
      msg("s-upd-msg"),
    );
  }

  function utf8b64(s) {
    const b = new TextEncoder().encode(s);
    let bin = "";
    for (const c of b) bin += String.fromCharCode(c);
    return btoa(bin);
  }

  async function installUpdate() {
    const f = $("s-upd-file").files[0];
    if (!f) { setMsg("s-upd-msg", "Choose the update bundle first.", true); return; }
    if (!await confirmDialog(`Install ${f.name} (${(f.size / 1048576).toFixed(1)} MiB) and reboot? The host keeps running; this box is unreachable for about a minute.`)) return;
    const prog = $("s-upd-prog");
    prog.hidden = false;
    setMsg("s-upd-msg", "Uploading...");
    const xhr = new XMLHttpRequest();
    xhr.open("PUT", "/api/system/update");
    xhr.setRequestHeader("X-CSRF-Token", csrf);
    xhr.setRequestHeader("X-Current-Password", utf8b64(val("s-upd-pw")));
    xhr.upload.onprogress = (e) => { if (e.lengthComputable) prog.value = e.loaded / e.total; };
    xhr.onload = () => {
      let d = null;
      try { d = JSON.parse(xhr.responseText); } catch (_) { /* not JSON */ }
      if (xhr.status === 202) { setMsg("s-upd-msg", "Uploaded. Checking and installing..."); pollUpdate(); return; }
      prog.hidden = true;
      setMsg("s-upd-msg", (d && d.error) || xhr.statusText, true);
    };
    xhr.onerror = () => { prog.hidden = true; setMsg("s-upd-msg", "Upload failed.", true); };
    xhr.send(f);
  }

  async function pollUpdate() {
    let st;
    try {
      st = await api("GET", "/api/system/update");
    } catch (_) {
      setMsg("s-upd-msg", "The box is rebooting. Reload this page in a minute.");
      return;
    }
    const text = { extracting: "Checking the bundle...", installing: "Writing the spare slot...", rebooting: "Installed. Rebooting into the new system; reload this page in a minute.", failed: "Update failed: " + (st.message || "") };
    setMsg("s-upd-msg", (text[st.state] || st.state) + (st.state === "failed" && st.log ? "\n" + st.log : ""), st.state === "failed");
    if (st.state === "extracting" || st.state === "installing" || st.state === "rebooting") setTimeout(pollUpdate, 2000);
  }

  /* System */

  function systemSection() {
    return section("System",
      el("div", { class: "row" },
        el("button", { class: "danger", text: "Reboot", onclick: () => power("reboot", "Reboot the KVM box? The host is not affected.") }),
        el("button", { class: "danger", text: "Power off", onclick: () => power("poweroff", "Power off the KVM box? You need physical access to turn it on again.") })),
      msg("s-sys-msg"),
      danger("Factory reset",
        el("p", { class: "hint", text: "Erases everything on the data partition: the password, SSH keys, network, Wi-Fi and all other settings, the certificate, sessions, virtual media images and the SSH host key. The box reboots into first-time setup (the setup code shows on the front screen). The installed software stays." }),
        field("Type RESET to confirm", el("input", { id: "s-reset-word", autocomplete: "off", spellcheck: "false" })),
        field("Current password", pwInput("s-reset-pw")),
        el("div", { class: "row" }, el("button", { class: "danger", text: "Erase everything and reboot", onclick: factoryReset })),
        msg("s-reset-msg"),
      ),
    );
  }

  async function power(op, text) {
    if (!await confirmDialog(text)) return;
    try {
      await api("POST", "/api/system/" + op, { confirm: true });
      setMsg("s-sys-msg", op === "reboot" ? "Rebooting..." : "Powering off...");
    } catch (e) {
      setMsg("s-sys-msg", e.message, true);
    }
  }

  async function factoryReset() {
    if (val("s-reset-word") !== "RESET") { setMsg("s-reset-msg", "Type RESET in capitals to confirm.", true); return; }
    if (!await confirmDialog("Erase all settings and data on this box and reboot into first-time setup? This cannot be undone.")) return;
    try {
      await api("POST", "/api/system/factory-reset", { confirm: "RESET", current_password: val("s-reset-pw") });
      setMsg("s-reset-msg", "Erasing and rebooting. Set the box up again from the front screen code.");
    } catch (e) {
      setMsg("s-reset-msg", e.message, true);
    }
  }

  setInterval(() => { if (csrf && !$("app").hidden) refreshPending(); }, 15000);
  const firstCheck = setInterval(() => {
    if (csrf && !$("app").hidden) { clearInterval(firstCheck); refreshPending(); }
  }, 1000);
})();
