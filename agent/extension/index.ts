// Pi extension for curral's built-in agent: registers the `chart` tool.
//
// Loaded with `pi -e <this file>` by `curral serve --agent`. The Pi process
// gets CURRAL_AGENT_URL and CURRAL_AGENT_TOKEN from curral; they are read
// when the tool runs. See README.md.

import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { type ChartParams, DESCRIPTION, PARAMETERS, prepareArguments, runChart } from "./src/tool.ts";

export default function chartExtension(pi: ExtensionAPI): void {
  pi.registerTool({
    name: "chart",
    label: "Chart",
    description: DESCRIPTION,
    promptSnippet: "Draw a chart from a SQL query and send it to the chat as an image",
    promptGuidelines: [
      "Use the chart tool when the person asks for a chart, graph or plot, or when a trend, comparison or distribution is clearer as a picture than as a table; aggregate in the chart tool's SQL so it returns few rows.",
    ],
    parameters: PARAMETERS as any,
    prepareArguments,
    async execute(_toolCallId: string, params: ChartParams, signal?: AbortSignal) {
      return runChart(params, { signal });
    },
  } as any);
}
