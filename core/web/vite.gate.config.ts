import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

export default defineConfig({
  plugins: [react()],
  root: "src/gate",
  base: "./",
  build: {
    outDir: "../../dist-gate",
    emptyOutDir: true,
  },
});
