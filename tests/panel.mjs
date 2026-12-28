// Открывает настоящую панель в Firefox и нажимает кнопки: node tests/panel.mjs <программа> [папка для снимков]
import { spawn, execFileSync } from "node:child_process";
import { mkdtemp, mkdir, readdir, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve as full } from "node:path";
import assert from "node:assert/strict";

const program = full(process.argv[2]);
const shots = process.argv[3];
const work = await mkdtemp(join(tmpdir(), "p2cm-"));
const sleep = (ms) => new Promise((resume) => setTimeout(resume, ms));
const started = [];

/** Запускает программу и ждёт её панель. */
async function launch(name, args) {
  const dir = join(work, name);
  await mkdir(dir);
  const env = { ...process.env, P2CALL_MEDIA_DIR: dir, P2CALL_MEDIA_TEST: "private", LANG: "ru_RU.UTF-8" };
  const child = spawn(program, args, { env, stdio: "ignore" });
  started.push(child);
  for (let i = 0; i < 100; i++) {
    try {
      const door = JSON.parse(await readFile(join(dir, "panel.json"), "utf8"));
      if ((await fetch(`http://${door.address}/`)).ok) return { ...door, dir, env, child };
    } catch { await sleep(100); }
  }
  throw new Error("панель не открылась");
}

const profile = join(work, "firefox");
await mkdir(profile);
const firefox = spawn("firefox", ["--headless", "--no-remote", "--profile", profile, "--remote-debugging-port", "0"], { stdio: ["ignore", "ignore", "pipe"] });
let failed = 0;
try {
  const url = await new Promise((resolve, reject) => {
    let log = "";
    firefox.stderr.on("data", (data) => { log += data; const found = /WebDriver BiDi listening on (ws:\S+)/.exec(log); if (found) resolve(found[1]); });
    setTimeout(() => reject(new Error(`Firefox не ответил: ${log}`)), 30000).unref();
  });
  const socket = new WebSocket(`${url}/session`);
  await new Promise((open, fail) => Object.assign(socket, { onopen: open, onerror: fail }));
  const waiting = new Map();
  const problems = [];
  let last = 0;
  socket.onmessage = ({ data }) => {
    const message = JSON.parse(data);
    if (message.id) {
      const { resolve, reject } = waiting.get(message.id);
      message.type === "error" ? reject(new Error(message.message)) : resolve(message.result);
    } else if (message.method === "log.entryAdded" && message.params.level === "error") problems.push(message.params.text);
  };
  const send = (method, params) => new Promise((resolve, reject) => { waiting.set(++last, { resolve, reject }); socket.send(JSON.stringify({ id: last, method, params })); });
  await send("session.new", { capabilities: { alwaysMatch: { unhandledPromptBehavior: { default: "ignore" } } } });
  await send("session.subscribe", { events: ["log.entryAdded"] });
  const { context } = await send("browsingContext.create", { type: "tab" });
  const run = async (expression) => {
    const answer = await send("script.evaluate", { expression: `(async () => JSON.stringify(await (${expression}) ?? null))()`, target: { context }, awaitPromise: true });
    if (answer.type === "exception") throw new Error(answer.exceptionDetails.text);
    return JSON.parse(answer.result.value);
  };
  const until = async (expression, patience = 8000) => {
    const end = Date.now() + patience;
    while (Date.now() < end) { if (await run(expression)) return; await sleep(60); }
    throw new Error(`не дождались: ${expression}`);
  };
  const click = async (text, place = "main") => {
    const find = `[...document.querySelectorAll(${JSON.stringify(`${place} button`)})].find((e) => e.textContent === ${JSON.stringify(text)})`;
    await until(`!!${find}`);
    await run(`void ${find}.click()`);
  };
  const write = (selector, text) => run(`(() => { const e = document.querySelector(${JSON.stringify(selector)}); e.focus(); e.value = ${JSON.stringify(text)}; })()`);
  const has = (text) => until(`document.body.innerText.includes(${JSON.stringify(text)})`);
  const go = async (address, [width, height] = [1000, 900]) => {
    await send("browsingContext.setViewport", { context, viewport: { width, height } });
    await send("browsingContext.navigate", { context, url: "about:blank", wait: "complete" });
    await send("browsingContext.navigate", { context, url: address, wait: "complete" });
    await run(`void (localStorage.lang = "ru")`).catch(() => {});
    await run(`void (window.confirm = () => true)`);
  };
  const shot = async (name) => {
    if (!shots) return;
    await mkdir(shots, { recursive: true });
    const { data } = await send("browsingContext.captureScreenshot", { context, origin: "document" });
    await writeFile(join(shots, `${name}.png`), Buffer.from(data, "base64"));
  };
  const test = async (name, what) => {
    problems.length = 0;
    try {
      await what();
      assert.deepEqual(problems, []);
      assert.ok(!/undefined|false|null|NaN/.test(await run("document.body.innerText")), "на странице служебные слова");
      // Ничего не вылезает за край.
      assert.ok(await run("document.documentElement.scrollWidth <= innerWidth"), "страница шире окна");
      console.log(`ok ${name}`);
    } catch (error) {
      failed++;
      console.log(`не вышло ${name}: ${error.message}`);
      await shot(`fail-${failed}`);
    }
  };

  const server = await launch("server", ["serve"]);
  const page = `http://${server.address}/#${server.token}`;
  const config = async () => JSON.parse(await readFile(join(server.dir, "config.json"), "utf8"));

  await test("без ключа панель закрыта", async () => {
    await go(`http://${server.address}/`);
    await run(`void (localStorage.lang = "ru")`);
    await go(`http://${server.address}/`);
    await has("Эта страница открывается только из самой программы");
    const answer = await fetch(`http://${server.address}/api/state`);
    assert.equal(answer.status, 401);
  });
  await test("ссылка готова сразу, а ключа в адресе не видно", async () => {
    await go(page);
    await until(`document.querySelector(".text")?.textContent.startsWith("turn:p")`);
    assert.equal(await run("location.hash"), "");
    const [link] = (await config()).links;
    assert.ok((await run(`document.querySelector(".text").textContent`)).startsWith(`turn:${link.user}:${link.password}@`));
    await until(`!document.querySelector(".lamp.wait")`, 40000);
    await shot("server");
  });
  await test("новую ссылку можно назвать, отозвать и удалить", async () => {
    await click("Новая ссылка");
    await write("#fresh", "Мама");
    await shot("new-link");
    await click("Создать");
    await has("Мама");
    const [, mother] = (await config()).links;
    assert.equal(mother.name, "Мама");
    await run(`void [...document.querySelectorAll(".link")][1].querySelectorAll("button.quiet")[2].click()`);
    await until(`!document.body.innerText.includes(${JSON.stringify(mother.password)})`);
    await run(`void [...document.querySelectorAll(".link")][1].querySelector("button.bad").click()`);
    await until(`!document.body.innerText.includes("Мама")`);
    assert.equal((await config()).links.length, 1);
  });
  await test("QR-код", async () => {
    await click("QR-код");
    await until(`document.querySelector(".qr path")?.getAttribute("d").length > 1000`);
    await shot("code");
  });
  await test("настройки сохраняются, а негодные нет", async () => {
    await write("input[name=address]", "media.example.com");
    await write("input[name=limit]", "500");
    await click("Дополнительно");
    await click("Сохранить", "form");
    await until(`document.querySelector("#notice").textContent === "Готово"`, 60000);
    assert.equal((await config()).limit_gb, 500);
    await until(`document.querySelector(".text").textContent.endsWith("@media.example.com")`);
    await write("input[name=address]", "http://плохо");
    await click("Сохранить", "form");
    await until(`document.querySelector("#notice").textContent.includes("Не похоже")`);
    assert.equal((await config()).address, "media.example.com");
  });
  await test("начатое не пропадает, пока человек пишет", async () => {
    await write("input[name=address]", "started.example");
    await sleep(3500);
    assert.equal(await run(`document.querySelector("input[name=address]").value`), "started.example");
  });
  await test("сервер можно выключить и включить", async () => {
    await run(`void document.querySelector(".power input").click()`);
    await has("Сервер выключен");
    assert.equal((await config()).off, true);
    await run(`void document.querySelector(".power input").click()`);
    await until(`!document.body.innerText.includes("Сервер выключен")`);
    assert.equal((await config()).off, false);
  });
  await test("видно, кто сейчас подключён", async () => {
    await has("Сейчас подключены");
    await has("Никого");
    const [link] = (await config()).links;
    const since = new Date(Date.now() - 65 * 60000).toISOString();
    const calls = [{ link: link.id, home: true, since, mbit: 0.1 }];
    const casts = [{ link: link.id, home: false, since, mbit: 6.2, viewers: 2, people: [{ home: true, since }, { home: false, since }] }];
    await run(`void (() => { const real = window.fetch; window.fetch = async (...ask) => { const got = await real(...ask); if (!String(ask[0]).includes("state")) return got; return new Response(JSON.stringify({ ...await got.json(), ...${JSON.stringify({ calls, casts })} }), { status: got.status }); }; })()`);
    await has("Стрим · Основная ссылка");
    await has("Зритель 2");
    await has("домашняя сеть · 1 ч 5 мин");
    await has("из интернета · 6.2");
    await shot("guests");
    await send("browsingContext.setViewport", { context, viewport: { width: 360, height: 740 } });
    await shot("guests-phone");
  });
  await test("база включается одним нажатием, вторым копируется код", async () => {
    await go(page);
    await click("Включить базу");
    await until(`document.querySelector(".text.long")?.textContent.startsWith("p2call1.")`);
    const code = JSON.parse(Buffer.from((await run(`document.querySelector(".text.long").textContent`)).slice(8), "base64url"));
    const { links, base } = await config();
    const [, own] = links;
    assert.ok(base && own.base && links.length === 2);
    assert.ok(code.u.startsWith(`p2call://${own.user}:${own.password}@`) && code.k && code.c.length === 43);
    assert.equal(await run(`[...document.querySelectorAll(".link h3")].filter((e) => e.textContent === "Основная ссылка").length`), 1);
    await click("QR-код");
    await until(`document.querySelector(".qr path")?.getAttribute("d").length > 1000`);
    await write("input[name=base_title]", "Друзья");
    await click("Сохранить", "form");
    await until(`document.querySelector("#notice").textContent === "Готово"`);
    assert.equal((await config()).base_title, "Друзья");
    await run(`void document.querySelectorAll("label.switch input")[2].click()`);
    await until(`!document.querySelectorAll("label.switch input")[2].checked`);
    await sleep(300);
    assert.equal((await config()).base_closed, true);
    await shot("base");
    await send("browsingContext.setViewport", { context, viewport: { width: 360, height: 740 } });
    await shot("base-phone");
    await click("Сменить код");
    await until(`document.querySelector(".text.long")?.textContent.startsWith("p2call1.") && !document.querySelector(".text.long").textContent.includes(${JSON.stringify(Buffer.from(own.password).toString("base64url").slice(2, 12))})`);
    assert.notEqual((await config()).links[1].password, own.password);
    // Пока людей нет, терять нечего. Появились — панель просит копию, а после сохранения успокаивается.
    assert.equal(await run(`document.querySelectorAll("p.warn").length`), 0);
    await run(`void (window.plainFetch = window.fetch, window.fetch = async (path, ask) => {
      const got = await window.plainFetch(path, ask);
      if (!got.headers.get("content-type")?.includes("json")) return got;
      const answer = await got.json();
      if (answer.base) answer.base.people = [{ id: "1", login: "anna", created: "2026-12-01T00:00:00Z", seen: "2026-12-01T00:00:00Z", online: false }];
      return new Response(JSON.stringify(answer), { status: got.status });
    })`);
    await until(`document.querySelector("p.warn")?.textContent.startsWith("Копии базы ещё нет")`);
    await shot("base-no-copy");
    await click("Сохранить копию");
    await until(`document.body.textContent.includes("Последняя копия:") && !document.querySelector("p.warn")`);
    await run(`void (window.fetch = window.plainFetch)`);
    // Копия каждый день: неверное не принимается, а готовая открывается паролем и здесь же.
    const folder = join(server.env.P2CALL_MEDIA_DIR, "copies");
    await run(`void (document.querySelector("details.link").open = true)`);
    const daily = async (place, one, two) => {
      await write("input[name=copy_place]", place);
      await write("input[name=copy_password]", one);
      await write("input[name=copy_again]", two);
      await click("Включить");
    };
    await daily(folder, "пароль копии", "другой пароль");
    await has("Пароли не совпали");
    await daily(join(tmpdir(), "p2cm-нет"), "пароль копии", "пароль копии");
    await has("В эту папку не записать");
    await shot("base-daily-form");
    await daily(folder, "пароль копии", "пароль копии");
    await has("Работает. Копии лежат в папке:");
    await shot("base-daily");
    const [sealed] = await readdir(folder);
    assert.match(sealed, /^p2call-base-[0-9a-f]{8}-\d{4}-\d\d-\d\d\.p2c$/);
    const bytes = [...await readFile(join(folder, sealed))];
    await run(`(window.confirm = () => true, HTMLInputElement.prototype.click = function () {
      const files = new DataTransfer();
      files.items.add(new File([new Uint8Array(${JSON.stringify(bytes)})], "copy.p2c"));
      this.files = files.files;
      this.dispatchEvent(new Event("change"));
    }, true)`);
    await click("Вернуть из копии");
    await has("Копия закрыта паролем");
    const open = async (password) => {
      await write("input[name=unlock]", password);
      await run(`void document.querySelector("input[name=unlock]").form.requestSubmit()`);
    };
    await open("не тот пароль");
    await has("Пароль не подошёл");
    await open("пароль копии");
    await until(`!document.querySelector("input[name=unlock]") && document.querySelector(".text.long")`);
    await click("Выключить копии");
    await until(`document.querySelector("details.link")`);
    assert.equal((await readdir(folder)).length, 1);
    const copy = await fetch(`http://${server.address}/api/base/copy`, { headers: { Authorization: `Bearer ${server.token}` } });
    const saved = await copy.arrayBuffer();
    assert.ok(copy.ok && saved.byteLength > 1000);
    assert.equal((await fetch(`http://${server.address}/api/base/copy`)).status, 401);
    const before = (await config()).links[1];
    const restore = (body) => fetch(`http://${server.address}/api/base/restore`, { method: "POST", headers: { Authorization: `Bearer ${server.token}` }, body });
    for (const bad of [new Uint8Array(0), new Uint8Array(9000), saved.slice(0, saved.byteLength / 2)]) assert.equal((await (await restore(bad)).json()).fault, "copy_bad");
    await run(`(window.confirm = () => true, true)`);
    await click("Сменить код");
    await sleep(500);
    assert.notEqual((await config()).links[1].password, before.password);
    assert.equal((await restore(saved)).status, 200);
    assert.equal((await config()).links[1].password, before.password);
    await has("Вернуть из копии");
  });
  await test("телефон", async () => {
    await go(page, [360, 740]);
    await has("Настройки");
    await shot("phone");
  });
  await test("английский", async () => {
    await click("English");
    await has("Settings");
    assert.ok(!/[а-яё]/i.test((await run(`document.querySelector("main").innerText`)).replace("Русский", "")), "остались русские слова");
    await click("Русский");
  });
  await test("меню в терминале", async () => {
    const said = execFileSync(program, ["menu", "ru"], { env: server.env, input: "2\nПапа\n9\n\n10\n10\n11\n\n12\n4\n12\n0\n", encoding: "utf8" });
    assert.match(said, /Папа/);
    assert.match(said, /Сервер запущен/);
    assert.match(said, /○ Сервер выключен/);
    assert.match(said, /Сейчас подключены\s+Никого/);
    assert.match(execFileSync(program, ["who", "ru"], { env: server.env, encoding: "utf8" }), /Никого/);
    assert.match(said, /База работает\. Отправьте код/);
    assert.ok((await config()).base && (await config()).links.some((one) => one.name === "Папа"));
  });

  server.child.kill();
  await new Promise((done) => server.child.once("exit", done));
  const desk = await launch("desk", []);
  await test("программа с окном: включить сервер здесь", async () => {
    await go(`http://${desk.address}/#${desk.token}`);
    await has("Где будет работать сервер?");
    await shot("desk");
    await click("Включить");
    await until(`document.querySelector(".text")?.textContent.startsWith("turn:p")`, 20000);
    await shot("desk-on");
    await run(`void document.querySelector(".power input").click()`);
    await has("Где будет работать сервер?");
  });
  await test("вход на другой компьютер: понятная ошибка", async () => {
    await write("input[name=host]", "127.0.0.1");
    await write("input[name=port]", "9");
    await write("input[name=password]", "secret");
    await click("Подключиться и настроить");
    await has("не отвечает по SSH");
    await shot("desk-error");
    assert.ok(!(await run("document.body.innerHTML")).includes("secret"));
    await click("Готово");
  });
  await test("закрыть программу", async () => {
    await click("Закрыть программу");
    await has("Программа закрыта");
    await until("true");
    for (let i = 0; i < 50 && desk.child.exitCode === null; i++) await sleep(100);
    assert.equal(desk.child.exitCode, 0);
  });
} finally {
  firefox.kill();
  for (const child of started) child.kill();
  await sleep(500);
  await rm(work, { recursive: true, force: true, maxRetries: 5 });
}
process.exit(failed ? 1 : 0);
