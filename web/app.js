// Панель медиасервера. Всё состояние живёт в программе, страница его только показывает.

const texts = await (await fetch("texts.json")).json();
let lang = localStorage.lang ?? (/^(ru|be|uk)/.test(navigator.language) ? "ru" : "en");
const t = (key) => texts[key]?.[lang] ?? key;

// Ключ приходит после # — такую часть адреса браузер никуда не отправляет. Сразу убираем его с глаз.
if (location.hash.length > 1) {
  sessionStorage.token = location.hash.slice(1);
  history.replaceState(null, "", location.pathname);
}

const page = document.getElementById("page");
let state = null;
let lost = false;
let locked = !sessionStorage.token;
let checking = false;
/** Что раскрыто и что начали писать: перерисовка этого не трогает. */
const view = { more: false, code: null, naming: null, fresh: false, there: false, key: false, ended: false, people: false, folder: "", unlock: null };

function h(kind, props, ...children) {
  const [tag, ...names] = kind.split(".");
  const element = document.createElement(tag);
  element.className = names.join(" ");
  for (const [name, value] of Object.entries(props ?? {})) {
    if (name in element) element[name] = value;
    else element.setAttribute(name, value);
  }
  element.append(...children.flat(9).filter((child) => child != null && child !== false && child !== ""));
  return element;
}

const button = (text, onclick, kind = "") => h(`button${kind && `.${kind}`}`, { type: "button", onclick }, text);

let hide;
function notice(text) {
  const place = document.getElementById("notice");
  place.textContent = text;
  place.classList.add("on");
  clearTimeout(hide);
  hide = setTimeout(() => place.classList.remove("on"), 4000);
}

async function ask(path, body) {
  const got = await fetch(`/api/${path}`, {
    method: body ? "POST" : "GET",
    headers: { Authorization: `Bearer ${sessionStorage.token}` },
    body: body && JSON.stringify(body),
  });
  if (got.status === 401) { locked = true; draw(); throw new Error("locked"); }
  const answer = await got.json();
  if (!got.ok) throw Object.assign(new Error(answer.fault), { fault: answer.fault, more: answer.more });
  return answer;
}

/** Чем кончилось дело с копией базы. Android зовёт это сам: файлы на телефоне выбирает приложение. */
window.copyDone = async (saved, fault) => {
  if (/^copy_password/.test(fault)) {
    // Копия закрыта: спрашиваем пароль и пробуем с ним.
    view.unlock = fault;
    draw(true);
    document.querySelector("input[name=unlock]")?.focus();
    return;
  }
  view.unlock = null;
  notice(t(fault || (saved ? "base_saved" : "base_restored")));
  if (!fault) { state = await (saved ? ask("base/copied", {}) : ask("state")); draw(true); }
};

/** Просит файл и ставит его на место базы. */
let picked;
async function send(password) {
  const got = await fetch("/api/base/restore", { method: "POST", headers: { Authorization: `Bearer ${sessionStorage.token}`, "P2Call-Password": encodeURIComponent(password) }, body: picked });
  window.copyDone(false, got.ok ? "" : (await got.json()).fault);
}
function restore() {
  if (window.Phone) return window.Phone.openBase();
  h("input", { type: "file", accept: ".db,.p2c", onchange: ({ target }) => { picked = target.files[0]; send(""); } }).click();
}

/** Поле для пароля копии, если она закрыта. */
const unlock = () => view.unlock && h("form.link", { onsubmit: (event) => {
  event.preventDefault();
  const password = event.target.unlock.value;
  window.Phone ? window.Phone.openAgain(password) : send(password);
} }, h("p", { role: "alert" }, t(view.unlock)), field("unlock", t("copy_password_own"), { type: "password", required: true }),
  h("div.row", null, h("button.main", null, t("base_restore")), button(t("cancel"), () => { view.unlock = null; draw(true); }, "quiet")));

/** Android выбрал папку, а потом записал в неё первую копию. */
window.folderDone = (name) => { view.folder = name; draw(true); };
window.autoDone = async (fault) => {
  notice(t(fault || "auto_on"));
  state = await ask("state");
  draw(true);
};

/** Копия каждый день: папка и пароль, дальше всё само. */
function daily(auto) {
  if (auto) return h("article.link", null, h("h3", null, t("auto")),
    auto.fault ? h("p.warn", { role: "status" }, t("auto_failed")) : h("p.soft", null, t("auto_works")), h("code.text", null, auto.place),
    h("div.row", null, auto.phone && button(t("auto_now"), () => window.Phone?.copyNow(), "quiet"), button(t("auto_off"), () => confirm(t("sure_auto_off")) && act("base/auto", { place: "" }), "quiet")));
  const phone = Boolean(window.Phone);
  const save = async (event) => {
    event.preventDefault();
    const form = event.target;
    if (form.copy_password.value !== form.copy_again.value) return notice(t("copy_differs"));
    if (phone && !view.folder) return notice(t("copy_choose_first"));
    const press = form.querySelector(".main");
    press.disabled = true;
    const done = await act("base/auto", { place: phone ? `phone:${view.folder}` : form.copy_place.value.trim(), password: form.copy_password.value }, phone ? "" : t("auto_on"));
    if (!done) press.disabled = false;
    else if (phone) window.Phone.copyNow();
  };
  return h("details.link", { open: Boolean(view.auto), ontoggle: (event) => { view.auto = event.target.open; } }, h("summary", null, t("auto")), h("p.soft", null, t("auto_note")),
    h("form", { onsubmit: save },
      phone ? h("div.row", null, button(t("copy_choose"), () => window.Phone.chooseFolder()), view.folder && h("strong", null, view.folder))
        : field("copy_place", t("copy_where"), { required: true, placeholder: "/media/usb/P2Call" }, t("copy_where_note")),
      field("copy_password", t("copy_password_own"), { type: "password", required: true, minLength: 8, maxLength: 100 }, t("copy_password_note")),
      field("copy_again", t("copy_again"), { type: "password", required: true }),
      h("div", null, h("button.main", null, t("turn_on")))));
}

/** Выполняет действие и показывает, что вышло. */
async function act(path, body, done) {
  try {
    state = await ask(path, body);
    draw(true);
    if (done) notice(done);
    return true;
  } catch (error) {
    if (error.fault) notice(error.more ? `${t(error.fault)}: ${error.more}` : t(error.fault));
    return false;
  }
}

async function copy(text) {
  try {
    await navigator.clipboard.writeText(text);
  } catch {
    const area = h("textarea", { value: text });
    document.body.append(area);
    area.select();
    document.execCommand("copy");
    area.remove();
  }
  notice(t("copied"));
}

const size = (bytes) => bytes >= 1e9 ? `${(bytes / 1e9).toFixed(1)} GB` : `${Math.round(bytes / 1e6)} MB`;
const fill = (text) => text.replaceAll("{port}", state.port).replaceAll("{min}", state.span_min)
  .replaceAll("{max}", state.span_max).replaceAll("{local}", state.check?.local ?? "");

function verdict() {
  const known = state.running ? (checking ? "wait" : state.check?.verdict ?? "wait") : "off";
  const lamp = { ok: "ok", p2p: "ok", off: "off", wait: "wait" }[known] ?? "";
  const hint = fill(texts[`hint_${known}`]?.[lang] ?? "");
  const turn = async (on) => {
    if (window.Phone) return on || window.Phone.stop();
    if (!on && state.casts.length + state.busy > 0 && !confirm(t("sure_off"))) return draw(true);
    checking = on;
    draw();
    await act("power", { on });
    checking = false;
    draw(true);
  };
  return h("section.verdict", null,
    h("div.power", null, toggle(t("power"), null, state.running, turn)),
    h(`span.lamp${lamp && `.${lamp}`}`),
    h("h2", null, t(`verdict_${known}`)),
    hint && h("p.soft", null, hint),
    h("div.row", null,
      state.running && h("button", { type: "button", disabled: checking, onclick: check }, checking ? t("checking") : t("check")),
      /^(router|p2p)/.test(known) && !state.router && button(t("router"), () => { checking = true; draw(); act("settings", { router: true }).then(() => { checking = false; draw(); }); }, known === "p2p" ? "" : "main")),
  );
}

/** Кто сейчас идёт через сервер. */
function guests() {
  if (!state.running) return null;
  const name = (id) => state.links.find((one) => one.id === id)?.name || t("link_main");
  const ago = (since) => {
    const minutes = Math.max(0, Math.floor((Date.now() - new Date(since)) / 60000));
    return minutes < 60 ? `${minutes} ${t("minutes")}` : `${Math.floor(minutes / 60)} ${t("hours")} ${minutes % 60} ${t("minutes")}`;
  };
  const row = (who, one, speed) => h("li", null, h("span", null, who),
    h("small", null, [t(one.home ? "from_home" : "from_away"), speed > 0 && `${speed} ${t("mbit")}`, ago(one.since)].filter(Boolean).join(" · ")));
  return h("section.block.guests", null, h("h2", null, t("guests")),
    h("p.soft", null, t("guests_note")),
    state.casts.map((one) => h("article.link", null, h("h3", null, `${t("guest_cast")} · ${name(one.link)}`),
      h("ul", null, row(t("guest_streamer"), one, one.mbit),
        one.people.length ? one.people.map((seat, i) => row(`${t("guest_viewer")} ${i + 1}`, seat)) : h("li", null, h("span.soft", null, t("no_viewers")))))),
    state.calls.length > 0 && h("article.link", null, h("h3", null, t("guest_calls")), h("ul", null, state.calls.map((one) => row(name(one.link), one, one.mbit)))),
    state.casts.length + state.calls.length === 0 && h("p", null, t("nobody")));
}

async function check() {
  checking = true;
  draw();
  await act("check", {});
  checking = false;
  draw();
}

function drawCode(rows) {
  const space = "http://www.w3.org/2000/svg";
  const picture = document.createElementNS(space, "svg");
  picture.setAttribute("viewBox", `0 0 ${rows.length} ${rows.length}`);
  picture.setAttribute("class", "qr");
  picture.setAttribute("role", "img");
  picture.setAttribute("aria-label", t("code"));
  const path = document.createElementNS(space, "path");
  path.setAttribute("d", rows.flatMap((row, y) => [...row].map((dot, x) => dot === "1" ? `M${x} ${y}h1v1h-1z` : "")).join(""));
  picture.append(path);
  return picture;
}

function link(one) {
  const name = one.name || t("link_main");
  const used = [size(one.month) + " " + t("month"), one.active > 0 && `${t("now")}: ${one.active}`];
  const line = (text) => [h("code.text", null, text), h("div.row", null,
    button(t("copy"), () => copy(text), "main"),
    window.Phone && button(t("share"), () => window.Phone.share(text)))];
  if (view.naming === one.id) {
    const input = h("input", { id: "naming", value: one.name, maxLength: 40, "aria-label": t("rename") });
    return h("form.link", { onsubmit: async (event) => { event.preventDefault(); if (await act("link/name", { id: one.id, name: input.value })) { view.naming = null; draw(true); } } },
      input, h("div.row", null, h("button.main", null, t("save")), button(t("cancel"), () => { view.naming = null; draw(true); })));
  }
  return h("article.link", null,
    h("div.name", null, h("h3", null, name), h("small", null, new Date(one.used).getFullYear() > 2000 ? used.filter(Boolean).join(" · ") : t("never"))),
    one.link ? line(one.link) : h("p.soft", null, t("link_wait")),
    view.code === one.id && one.code && drawCode(one.code),
    h("div.row", null,
      one.code && button(t("code"), () => { view.code = view.code === one.id ? null : one.id; draw(); }, "quiet"),
      button(t("rename"), () => { view.naming = one.id; draw(true); document.getElementById("naming").focus(); }, "quiet"),
      button(t("renew"), () => confirm(t("sure_renew")) && act("link/renew", { id: one.id }), "quiet"),
      button(t("drop"), () => confirm(t("sure_drop")) && act("link/drop", { id: one.id }), "quiet.bad")));
}

function links() {
  const input = h("input", { id: "fresh", maxLength: 40, "aria-label": t("ask_name"), placeholder: t("ask_name") });
  return h("section.block", null,
    h("div.head", null, h("h2", null, t("links")), !view.fresh && button(t("new_link"), () => { view.fresh = true; draw(true); document.getElementById("fresh").focus(); })),
    h("p.soft", null, `${t("link_one")} ${t("where_paste")} ${t("links_note")}`),
    view.fresh && h("form.link", { onsubmit: async (event) => { event.preventDefault(); if (await act("link/new", { name: input.value })) { view.fresh = false; draw(true); } } },
      input, h("div.row", null, h("button.main", null, t("create")), button(t("cancel"), () => { view.fresh = false; draw(true); }))),
    state.links.map(link));
}

/** База данных: включается здесь же, а друзьям достаётся один код. */
function base() {
  const own = state.base;
  const turn = async (on) => {
    if (!on && !confirm(t("sure_base_off"))) return draw(true);
    await act("base/power", { on }, on && t("base_ready"));
  };
  if (!own.on) return h("section.block", null, h("h2", null, t("base")), h("p.soft", null, t("base_what")), h("div.row", null, button(t("base_turn_on"), () => turn(true), "main"),
    button(t("base_restore"), restore, "quiet")), unlock());
  const reset = async (one) => {
    if (!confirm(t("sure_reset"))) return;
    try {
      const { password } = await ask(`base/reset/${one.id}`, {});
      view.reset = { login: one.login, password };
      draw(true);
    } catch (error) {
      if (error.fault) notice(t(error.fault));
    }
  };
  const save = async () => {
    const got = await fetch("/api/base/copy", { headers: { Authorization: `Bearer ${sessionStorage.token}` } });
    if (!got.ok) return notice(t("base_failed"));
    const file = URL.createObjectURL(await got.blob());
    h("a", { href: file, download: `p2call-base-${new Date().toISOString().slice(0, 10)}.db` }).click();
    setTimeout(() => URL.revokeObjectURL(file), 60000);
    window.copyDone(true, "");
  };
  // Другой копии у базы нет: сломается устройство — пропадут аккаунты и серверы.
  const stale = own.people.length > 0 && !(Date.now() - Date.parse(own.copied) < 30 * 86400000);
  const seen = (one) => new Date(one.seen).getFullYear() > 2000 ? `${t("seen")} ${new Date(one.seen).toLocaleDateString(lang)}` : t("never");
  const person = (one) => h("li.person", null, h("span", null, h("strong", null, one.login), h("small", null, one.online ? t("online") : seen(one))),
    h("span.row", null, button(t("reset"), () => reset(one), "quiet"), button(t("remove_person"), () => confirm(`${t("sure_person")} ${one.login}?`) && act("base/remove", { id: one.id }), "quiet.bad")));
  return h("section.block", null,
    h("h2", null, t("base")),
    toggle(t("base_works"), null, true, turn),
    h("article.link", null, h("h3", null, t("base_code")), h("p.soft", null, t("base_code_note")),
      own.text ? h("code.text.long", null, own.text) : h("p.soft", null, t("link_wait")),
      own.text && h("div.row", null, button(t("copy"), () => copy(own.text), "main"), window.Phone && button(t("share"), () => window.Phone.share(own.text)),
        own.code && button(t("code"), () => { view.code = view.code === "base" ? null : "base"; draw(true); }, "quiet"),
        button(t("renew_code"), () => confirm(t("sure_renew_code")) && act("base/renew", {}), "quiet")),
      view.code === "base" && own.code && drawCode(own.code)),
    toggle(t("base_open"), t("base_open_note"), !own.closed, (on) => act("base/settings", { closed: !on })),
    h("form", { onsubmit: (event) => { event.preventDefault(); act("base/settings", { title: event.target.base_title.value }, t("done")); } },
      field("base_title", t("base_title"), { value: own.title, maxLength: 40, placeholder: t("base_title_hint") }),
      h("div", null, h("button", null, t("save")))),
    h("div.head", null, h("h3", null, `${t("accounts")}: ${own.people.length}`), own.people.length > 0 && button(t(view.people ? "hide" : "show"), () => { view.people = !view.people; draw(true); }, "quiet")),
    view.reset && h("article.link", null, h("p", null, `${t("reset_done")} ${view.reset.login}:`), h("code.text", null, view.reset.password), h("p.soft", null, t("reset_note")),
      h("div.row", null, button(t("copy"), () => copy(view.reset.password), "main"), button(t("done"), () => { view.reset = null; draw(true); }))),
    view.people && h("ul", null, own.people.map(person)),
    h("div", null, stale && h("p.warn", { role: "status" }, own.copied ? t("copy_old") : t("copy_none")), h("p.soft", null, t("base_copy_note")), own.copied && h("p.soft", null, `${t("copy_last")} ${new Date(own.copied).toLocaleDateString(lang)}`), h("div.row", null,
      button(t("base_copy"), () => window.Phone ? window.Phone.saveBase() : save(), "quiet"),
      button(t("base_restore"), () => confirm(t("sure_restore")) && restore(), "quiet")), unlock(), daily(own.auto)));
}

const field = (name, text, props, note) => h("label.field", null, h("span", null, text), h("input", { name, autocomplete: "off", spellcheck: false, ...props }), note && h("small", null, note));
const toggle = (text, note, checked, onchange) => h("label.switch", null, h("span.title", null, text), h("input", { type: "checkbox", checked, onchange: (event) => onchange(event.target.checked) }), note && h("small", null, note));

function settings() {
  const save = async (event) => {
    event.preventDefault();
    const form = event.target;
    const sent = { address: form.address.value, limit_gb: Number(form.limit.value || 0), port: Number(form.port.value), min: Number(form.min.value), max: Number(form.max.value), duck_name: form.duck_name.value };
    if (form.duck_token.value) sent.duck_token = form.duck_token.value;
    const press = form.querySelector(".main");
    press.disabled = true;
    press.textContent = t("checking");
    await act("settings", sent, t("done"));
    press.disabled = false;
    press.textContent = t("save");
  };
  return h("section.block", null, h("h2", null, t("settings")),
    toggle(t("router"), t("router_note"), state.router, async (on) => { checking = true; draw(); await act("settings", { router: on }); checking = false; draw(true); }),
    toggle(t("beacon"), t("beacon_note"), !state.silent, (on) => act("settings", { silent: !on })),
    state.desk && toggle(t("autostart"), null, state.desk.autostart, (on) => act("desk/autostart", { on })),
    h("form", { onsubmit: save },
      field("address", t("address"), { value: state.address, placeholder: "media.example.com" }, t("address_note")),
      field("limit", t("limit"), { type: "number", min: 0, value: state.limit_gb }, t("limit_note")),
      h("div", { hidden: view.more }, button(t("more"), (event) => { view.more = true; for (const part of document.querySelectorAll(".more")) part.hidden = false; event.target.parentElement.hidden = true; }, "quiet")),
      h("div.more", { hidden: !view.more }, h("div", null, h("span.title", null, t("duck")), h("p.soft", null, t("duck_note"))),
      h("div.two", null, field("duck_name", t("duck_name"), { value: state.duck_name }), field("duck_token", t("duck_token"), { type: "password", placeholder: state.duck_ready ? "••••••••" : "" })),
      h("div", null, h("span.title", null, t("ports")), h("p.soft", null, state.desk || window.Phone ? "" : t("ports_note"))),
      h("div.two", null, field("port", t("port_main"), { type: "number", value: state.port }), field("min", t("port_from"), { type: "number", value: state.min }), field("max", t("port_to"), { type: "number", value: state.max }))),
      h("div", null, h("button.main", null, t("save")))));
}

function log() {
  const at = (time) => new Date(time).toLocaleString(lang, { day: "2-digit", month: "2-digit", hour: "2-digit", minute: "2-digit" });
  return h("section.block", null, h("h2", null, t("log")),
    h("p.soft", null, `${size(state.month)} ${t("month")} · ${t("ports_busy")}: ${state.busy} / ${state.span_max - state.span_min + 1} · ${t("refused")}: ${state.refused}`),
    h("ul", null, state.log.slice(-12).reverse().map((entry) => h("li", null, h("time", null, at(entry.at)), h("span", null, `${t(entry.key)} ${entry.more ?? ""}`)))));
}

let opened = null;
/** Что ввели для входа: понадобится ещё раз, если человек согласится с отпечатком. */
let entry = null;

function enter(body) {
  entry = { ...body, lang };
  opened = null;
  return act("desk/remote", entry);
}

function there() {
  const job = state.desk.job;
  if (job) {
    const over = async () => { entry = null; await act("desk/done", {}); };
    if (job.open && opened !== job.open) {
      opened = job.open;
      entry = null;
      window.open(job.open, "_blank", "noopener");
    }
    return h("div.link", { id: "job" },
      h("h3", null, job.host),
      job.key ? [h("p.title", null, t("trust_title")), h("p.soft", null, t("trust_note")), h("code.text", null, job.key),
        h("div.row", null, entry && button(t("trust_yes"), () => enter({ ...entry, trust: job.key }), "main"), button(t("cancel"), over))]
        : [h("pre.lines", null, job.lines.join("\n")),
          job.fault && h("p.fault", null, t(job.fault), job.more && `: ${job.more}`),
          job.open && h("p", null, t("ready_there")),
          !job.busy && !job.fault && !job.open && h("p", null, t("removed")),
          !job.busy && h("div.row", null, job.open && button(t("open_there"), () => window.open(job.open, "_blank", "noopener"), "main"), button(t("done"), over))]);
  }
  const form = (server) => {
    const send = async (event, action = "open") => {
      event.preventDefault();
      const box = event.target.closest("form");
      const key = box.key?.files?.[0] ? await box.key.files[0].text() : "";
      await enter({ do: action, host: server?.host ?? box.host.value, port: server?.port ?? Number(box.port.value || 22), user: server?.user ?? box.user.value, password: box.password.value, key, passphrase: box.passphrase?.value ?? "" });
    };
    return h("form.link", { onsubmit: send },
      server ? h("h3", null, `${server.user}@${server.host}`)
        : h("div.two", null, field("host", t("host"), { required: true, placeholder: "203.0.113.5" }), field("user", t("user"), { value: "root", required: true }), field("port", t("port"), { type: "number", value: 22 })),
      field("password", t("password"), { type: "password" }, server ? null : t("password_note")),
      view.key ? h("div.two", null, field("key", t("or_key"), { type: "file" }), field("passphrase", t("passphrase"), { type: "password" })) : null,
      h("div.row", null, h("button.main", null, server ? t("open") : t("enter_there")),
        !view.key && button(t("or_key"), () => { view.key = true; draw(true); }, "quiet"),
        server && [button(t("update"), (event) => send(event, "update"), "quiet"),
          button(t("remove"), (event) => confirm(t("sure_remove")) && send(event, "remove"), "quiet.bad"),
          button(t("forget"), () => act("desk/forget", { host: server.host }), "quiet")]));
  };
  return [state.desk.servers.map(form), (view.there || !state.desk.servers.length) ? form(null) : h("div", null, button(t("new_server"), () => { view.there = true; draw(true); }))];
}

function desk() {
  return h("section.block", null,
    h("h2", null, t("desk_there")), h("p.soft", null, t("desk_there_note")), there());
}

const shell = (...content) => [
  h("header.top", null, h("img", { src: "icon.svg", alt: "" }), h("h1", null, t("title")),
    button(lang === "ru" ? "English" : "Русский", () => { lang = lang === "ru" ? "en" : "ru"; localStorage.lang = lang; draw(true); }, "lang")),
  ...content].filter((part) => part instanceof Node || Array.isArray(part)).flat(9);

let last = "";
/** Перерисовывает, если есть что. Пока человек пишет или выделяет, страницу не трогаем. */
function draw(force = false) {
  document.documentElement.lang = lang;
  if (view.ended) return page.replaceChildren(...shell(h("p", null, t("quitted"))));
  if (locked) return page.replaceChildren(...shell(h("section.verdict", null, h("span.lamp.off"), h("h2", null, t("locked")), h("p.soft", null, t("locked_note")))));
  if (!state) return page.replaceChildren(...shell(h("p.soft", null, lost ? t("lost") : "…")));
  // Пока кто-то подключён, раз в минуту меняется и время его разговора.
  const minute = state.casts.length + state.calls.length > 0 && Math.floor(Date.now() / 60000);
  const now = JSON.stringify([state, view, checking, lost, lang, minute]);
  if (!force && now === last) return;
  const typing = page.contains(document.activeElement) && document.activeElement.matches("input");
  const job = state.desk?.job;
  if (!force && typing) {
    document.querySelector(".verdict")?.replaceWith(verdict());
    return;
  }
  last = now;
  const kept = document.querySelector(".lines")?.scrollTop;
  // Начатые, но не сохранённые поля переживают перерисовку.
  const typed = [...page.querySelectorAll("form input")].filter((input) => input.type !== "file" && input.value !== input.defaultValue).map((input) => [input.name || input.id, input.value]);
  const on = state.running || !state.desk;
  page.replaceChildren(...shell(
    lost && h("p.fault", null, t("lost")),
    state.newest && h("div.warn", null, h("p", null, `${t("newer")} ${state.newest}`), h("small", null, state.desk || window.Phone ? "github.com/BooperFlow/P2Call-Media/releases/latest" : "p2call-media update")),
    window.Phone && !window.Phone.free() && h("div.warn", null, h("p", null, t("phone_battery")), button(t("phone_allow"), () => window.Phone.setFree(), "main")),
    state.desk && !state.desk.local && h("h2.lead", null, t("desk_title")),
    state.desk && !state.desk.local ? h("section.block", null, h("h2", null, t("desk_here")), h("p.soft", null, t("desk_here_note")), h("div", null, button(t("turn_on"), () => act("power", { on: true }), "main"))) : verdict(),
    window.Phone && h("p.soft.after", null, t("phone_note")),
    guests(),
    base(),
    on && links(),
    state.desk && desk(),
    on && settings(),
    on && log(),
    state.desk && h("section.block", null, h("p.soft", null, t("quit_note")), h("div", null, button(t("quit"), async () => { await act("desk/quit", {}); view.ended = true; draw(); }))),
    h("small", null, `P2Call Media ${state.version}`)));
  if (!force) for (const [name, value] of typed) {
    const input = page.querySelector(`form input[name="${name}"], #${CSS.escape(name)}`);
    if (input) input.value = value;
  }
  const lines = document.querySelector(".lines");
  if (lines) lines.scrollTop = job?.busy ? lines.scrollHeight : kept ?? lines.scrollHeight;
}

async function follow() {
  for (;;) {
    if (!locked && !view.ended && !document.hidden) {
      try {
        state = await ask("state");
        lost = false;
      } catch {
        lost = !locked;
      }
      draw();
    }
    await new Promise((resume) => setTimeout(resume, state?.desk?.job?.busy || !state?.check ? 1000 : 3000));
  }
}

draw();
follow();
