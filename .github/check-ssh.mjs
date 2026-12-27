// Ставит сервер на эту же машину так, как это делает программа с окном: по SSH и с паролем.
// Только для временных машин GitHub: node .github/check-ssh.mjs <программа> <пользователь> <пароль>
import { spawn } from "node:child_process";
import { mkdtemp, readFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import assert from "node:assert/strict";

const [program, user, password] = process.argv.slice(2);
const dir = await mkdtemp(join(tmpdir(), "p2cm-"));
const sleep = (ms) => new Promise((done) => setTimeout(done, ms));
const desk = spawn(resolve(program), [], { stdio: "inherit", env: { ...process.env, P2CALL_MEDIA_DIR: dir, P2CALL_MEDIA_TEST: "private", P2CALL_MEDIA_INSTALLER: resolve("dist/install.sh") } });
try {
  let door;
  for (let i = 0; i < 50 && !door; i++) {
    door = await readFile(join(dir, "panel.json"), "utf8").then(JSON.parse, () => sleep(100));
  }
  const ask = async (path, body, place = door) => {
    const got = await fetch(`http://${place.address}/api/${path}`, { method: body ? "POST" : "GET", headers: { Authorization: `Bearer ${place.token}` }, body: body && JSON.stringify(body) });
    return got.json();
  };
  const visit = async (more) => {
    await ask("desk/done", {});
    await ask("desk/remote", { do: "open", host: "127.0.0.1", port: 22, user, password, lang: "ru", ...more });
    for (;;) {
      const { desk: { job } } = await ask("state");
      if (!job.busy) return job;
      await sleep(500);
    }
  };
  const first = await visit({});
  assert.match(first.key ?? "", /^SHA256:/, JSON.stringify(first));
  const done = await visit({ trust: first.key });
  console.log(done.lines.join("\n"));
  assert.ok(done.open, JSON.stringify(done));
  // Панель того компьютера видна здесь через SSH.
  const there = new URL(done.open);
  const state = await ask("state", null, { address: there.host, token: there.hash.slice(1) });
  assert.equal(state.running, true);
  assert.equal(state.links.length, 1);
  assert.equal((await visit({ password: "wrong" })).fault, "wrong_login");
  const gone = await visit({ do: "remove" });
  assert.equal(gone.fault, undefined, JSON.stringify(gone));
  assert.equal((await ask("state")).desk.servers.length, 0);
  console.log("Установка по SSH работает");
} finally {
  desk.kill();
}
