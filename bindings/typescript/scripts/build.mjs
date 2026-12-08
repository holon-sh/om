import { build } from "esbuild";
import { readFile, rm } from "node:fs/promises";
import { resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { gzipSync } from "node:zlib";

const root = fileURLToPath(new URL("../", import.meta.url));
const wasm = resolve(root, process.env.OM_WASM_PATH || "../../build/om.wasm");

await rm(resolve(root, "dist"), { recursive: true, force: true });
await build({
  entryPoints: [resolve(root, "src/index.ts")],
  outdir: resolve(root, "dist"),
  bundle: true,
  splitting: true,
  format: "esm",
  platform: "neutral",
  target: "es2022",
  logLevel: "warning",
  plugins: [
    {
      name: "om-wasm",
      setup(build) {
        build.onResolve({ filter: /^om:wasm$/ }, () => ({ path: "om.wasm", namespace: "om-wasm" }));
        build.onLoad({ filter: /.*/, namespace: "om-wasm" }, async () => ({ contents: gzipSync(await readFile(wasm), { level: 9 }), loader: "binary" }));
      },
    },
  ],
});
