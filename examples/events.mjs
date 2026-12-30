// Node.js 20+. Print Curral query events as JSON lines. See docs/logging.md.
import { createInterface } from "node:readline";
import { Readable } from "node:stream";
import { setTimeout as sleep } from "node:timers/promises";

const { CURRAL_USER, CURRAL_PASSWORD, CURRAL_EVENTS_URL } = process.env;
if (!CURRAL_USER || !CURRAL_PASSWORD) {
  throw new Error("Set CURRAL_USER and CURRAL_PASSWORD");
}
const url = CURRAL_EVENTS_URL || "http://127.0.0.1:8080/v1/events";
const headers = {
  Authorization: "Basic " + Buffer.from(CURRAL_USER + ":" + CURRAL_PASSWORD).toString("base64"),
  Accept: "text/event-stream",
};

while (true) {
  try {
    const response = await fetch(url, { headers, redirect: "manual" });
    if (!response.ok) {
      await response.body?.cancel();
      if (response.status < 500) {
        console.error("HTTP", response.status, "Check credentials, URL and filters");
        process.exit(1);
      }
      throw new Error("HTTP " + response.status);
    }
    if (!response.headers.get("content-type")?.startsWith("text/event-stream")) {
      console.error("Expected text/event-stream");
      process.exit(1);
    }
    console.error("Connected");
    const lines = createInterface({ input: Readable.fromWeb(response.body), crlfDelay: Infinity });
    let cursor;
    // Curral sends one JSON data line per event and ':' heartbeats.
    for await (const line of lines) {
      if (line.startsWith("id: ")) cursor = line.slice(4);
      if (line.startsWith("data: ")) {
        console.log(JSON.stringify(JSON.parse(line.slice(6))));
        if (cursor) headers["Last-Event-ID"] = cursor;
      }
    }
  } catch (error) {
    console.error(error.message);
  }
  await sleep(2000);
}
