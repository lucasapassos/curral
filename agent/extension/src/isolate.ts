// renderIsolated renders in a worker thread with a hard timeout. Where a
// worker cannot load the TypeScript sources (a runtime without type
// stripping for workers), it falls back to rendering in-thread: the input is
// bounded by the row, series and facet limits either way.

import { Worker } from "node:worker_threads";
import { type ChartInput, renderChart } from "./render.ts";
import { SpecError } from "./spec.ts";

export type Rendered = Awaited<ReturnType<typeof renderChart>>;

export class RenderTimeout extends Error {
  constructor(ms: number) {
    super(`rendering took longer than ${Math.round(ms / 1000)} s; draw fewer marks or aggregate in SQL`);
    this.name = "RenderTimeout";
  }
}

let workerBroken = false;

/** workerAvailable reports whether renders still run in a worker thread. */
export function workerAvailable(): boolean {
  return !workerBroken;
}

export async function renderIsolated(input: ChartInput, timeoutMs: number): Promise<Rendered> {
  if (workerBroken) return renderChart(input);
  let worker: Worker;
  try {
    worker = new Worker(new URL("./worker.ts", import.meta.url));
  } catch {
    workerBroken = true;
    return renderChart(input);
  }
  return new Promise<Rendered>((resolve, reject) => {
    let ready = false;
    let settled = false;
    const finish = (fn: () => void) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      void worker.terminate();
      fn();
    };
    const timer = setTimeout(() => finish(() => reject(new RenderTimeout(timeoutMs))), timeoutMs);
    worker.on("message", (m: any) => {
      if (m && m.ready) {
        ready = true;
        worker.postMessage(input);
        return;
      }
      if (m && m.ok) {
        const r = m.result as Rendered;
        r.png = new Uint8Array(r.png);
        finish(() => resolve(r));
      } else {
        const msg = String(m?.message ?? "rendering failed");
        finish(() => reject(m?.name === "SpecError" ? new SpecError(msg) : new Error(msg)));
      }
    });
    worker.on("error", (err) => {
      if (!ready) {
        // The worker could not even start: render in-thread from now on.
        workerBroken = true;
        finish(() => renderChart(input).then(resolve, reject));
        return;
      }
      finish(() => reject(err));
    });
    worker.on("exit", (code) => {
      if (!settled) finish(() => reject(new Error(`the renderer stopped unexpectedly (exit code ${code})`)));
    });
  });
}
