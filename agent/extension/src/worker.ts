// Runs renderChart in a worker thread so that the render timeout can stop
// it: synchronous Plot and resvg work cannot be interrupted in-thread.

import { parentPort } from "node:worker_threads";
import { renderChart } from "./render.ts";

const port = parentPort;
if (port) {
  port.on("message", async (input) => {
    try {
      const r = await renderChart(input);
      port.postMessage({ ok: true, result: r }, [r.png.buffer as ArrayBuffer]);
    } catch (err) {
      const e = err instanceof Error ? err : new Error(String(err));
      port.postMessage({ ok: false, name: e.name, message: e.message });
    }
  });
  port.postMessage({ ready: true });
}
