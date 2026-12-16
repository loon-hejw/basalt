// Pass the built module URL to exercise the TypeScript package against a test controller.
import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import { pathToFileURL } from "node:url";

const { APIError, Client } = await import(pathToFileURL(process.argv[2]));
const client = new Client(process.env.BASALT_SERVER, process.env.BASALT_TOKEN);
const spec = JSON.parse(process.env.BASALT_TEST_SPEC);
const key = randomUUID();
const { id } = await client.create(spec, key);
try {
  assert.equal((await client.create(spec, key)).id, id);
  await client.wait(id);
  assert((await client.list()).some(task => task.id === id));
  const payload = Uint8Array.from({ length: 20736 }, (_, n) => n % 256);
  await client.put(id, "roundtrip.bin", payload);
  assert.deepEqual(await client.read(id, "roundtrip.bin"), payload);
  const command = await client.exec(id, ["sh", "-c", "printf ready; exit 7"]);
  assert.equal(command.exit_code, 7);
  assert.equal(command.stdout, "ready");
  await assert.rejects(client.install(id, ["unused"]),
    err => err instanceof APIError && err.status === 403 && !err.outcomeUnknown);
  await client.stop(id);
  await client.wait(id, "stopped");
  await client.start(id);
  await client.wait(id);
  assert.deepEqual(await client.read(id, "roundtrip.bin"), payload);
} finally {
  await client.remove(id);
  await client.wait(id, "deleted");
}
if (process.env.BASALT_TEST_TEMPLATE) {
  const { id } = await client.claim(process.env.BASALT_TEST_TEMPLATE);
  try {
    await client.wait(id);
  } finally {
    await client.release(id);
    await client.wait(id, "deleted");
  }
}
console.log("TypeScript SDK round trip passed");
