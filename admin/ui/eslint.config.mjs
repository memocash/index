// ESLint is pinned to 9 (end of life) because Next 16's lint stack does not
// run on ESLint 10: Next's bundled Babel parser lacks scopeManager.addGlobals
// and eslint-plugin-react 7.37 calls the removed context.getFilename. Move to
// ESLint 10 once both are fixed upstream.
import { defineConfig, globalIgnores } from "eslint/config";
import nextVitals from "eslint-config-next/core-web-vitals";

export default defineConfig([
  ...nextVitals,
  globalIgnores([".next/**", "out/**", "build/**", "next-env.d.ts"]),
]);
