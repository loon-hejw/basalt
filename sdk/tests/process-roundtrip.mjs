// Run against a real session from sandbox/tests/cluster-lima.py --phase2.
import assert from "node:assert/strict";
import {setTimeout as pause} from "node:timers/promises";
import {Client} from "../typescript/dist/index.js";

const id = process.argv[2];
const client = new Client(process.env.BASALT_SERVER, process.env.BASALT_TOKEN);
const {process_id: pid} = await client.startProcess(id, ["/bin/sh", "-c",
  'stty -echo; printf ready; IFS= read -r word; printf "%s " "$word"; stty size; exit 9'], {pty: true, rows: 20, cols: 60});
assert((await client.listProcesses(id)).some(p => p.process_id === pid));
let socket = await client.attachProcess(id, pid);
const bytes = page => Buffer.concat(page.frames.map(f => f.data)).toString();
try {
  let output = "";
  while (!output.includes("ready")) output += bytes(await socket.read());
  await client.resizePty(id, pid, 32, 92);
  socket = await socket.reconnect();
  await socket.write(Buffer.from("node\n"));
  output = "";
  for (;;) {
    const page = await socket.read();
    output += bytes(page);
    if (page.state === "exited" && page.next === page.end) {
      assert.equal(page.exit_code, 9);
      assert.match(output, /node 32 92/);
      assert(!output.includes("ready"));
      break;
    }
  }
} finally {
  socket.close();
}
const {process_id: flood} = await client.startProcess(id, ["/bin/busybox", "head", "-c", "4325376", "/dev/zero"]);
let replay;
do {
  await pause(100);
  replay = await client.processOutput(id, flood);
} while (replay.state !== "exited");
assert(replay.truncated && replay.earliest > 0 && replay.end === 4325376);
const {process_id: sleeper} = await client.startProcess(id, ["/bin/sleep", "90"]);
await client.signalProcess(id, sleeper, "TERM");
while ((await client.processOutput(id, sleeper)).state !== "exited") await pause(100);
assert.equal((await client.processOutput(id, sleeper)).exit_code, 143);
console.log("TypeScript PTY, resize, reconnect, signal, exit and replay window passed");
