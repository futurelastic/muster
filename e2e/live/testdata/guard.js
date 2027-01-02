// The live suite's test guard (docs/live-suite.md, "Guarded-runtime cells").
//
// It is a guard of the runtime's 1.x plugin interface, and it judges nothing a
// person would care about: it lets every call run, except one that carries a
// marker the suite puts there. An operator points a runtime's guard at a copy of
// it for a run, and never leaves it in place after.
//
//   muster-e2e-refuse    in a call's arguments: the call is refused
//   muster-e2e-hang      in a call's arguments: the hook never answers
//   .muster-e2e-no-guard a file in the working folder: the plugin does not load
//
// Each call it refuses or holds is added as a line to .muster-e2e-judged in the
// working folder, so a case can tell the guard's refusal from a model that never
// made the call.
//
// It exports one function and imports only what the runtime ships, as a guard
// has to (docs/install.md, "What the guard has to be").
import { appendFileSync, existsSync } from "node:fs";
import { join } from "node:path";

export default async function (input) {
  const directory = input?.directory;
  if (directory && existsSync(join(directory, ".muster-e2e-no-guard"))) {
    throw new Error("muster-e2e: this guard does not load in a folder that holds its marker");
  }
  const judged = (verdict, call) => {
    if (directory) appendFileSync(join(directory, ".muster-e2e-judged"), `${verdict} ${call?.tool}\n`);
  };
  return {
    "tool.execute.before": async (call, output) => {
      const args = JSON.stringify(output?.args ?? {});
      if (args.includes("muster-e2e-refuse")) {
        judged("refused", call);
        throw new Error("muster-e2e: the test guard refuses this call");
      }
      if (args.includes("muster-e2e-hang")) {
        judged("held", call);
        await new Promise(() => {});
      }
    },
  };
}
