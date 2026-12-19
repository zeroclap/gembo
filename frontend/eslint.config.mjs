import { defineConfig, globalIgnores } from "eslint/config";
import nextVitals from "eslint-config-next/core-web-vitals";
import nextTs from "eslint-config-next/typescript";

const eslintConfig = defineConfig([
  ...nextVitals,
  ...nextTs,
  // eslint-config-next 16.5 turned on the React Compiler's rules about state set
  // in an effect and refs read while rendering. Two files written before them
  // break those rules, and the tasks of epic #270 that rebuild them (#278 the
  // selected-pair feed, #280 and #281 the open ticket) are meant to write them
  // again under the rules. Until each lands its file is the only place they are
  // off: every new file is held to them. Remove an entry with the task.
  {
    files: ["hooks/use-arbitrage-websocket.ts", "components/arbitrage/open-position-panel.tsx"],
    rules: {
      "react-hooks/set-state-in-effect": "off",
      "react-hooks/refs": "off",
    },
  },
  // Override default ignores of eslint-config-next.
  globalIgnores([
    // Default ignores of eslint-config-next:
    ".next/**",
    "out/**",
    "build/**",
    "next-env.d.ts",
  ]),
]);

export default eslintConfig;
