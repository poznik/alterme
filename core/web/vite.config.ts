import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

export default defineConfig({
  plugins: [react()],
  build: { outDir: "dist", emptyOutDir: true },
  // The core serves only HTTPS with a self-signed certificate.
  server: { proxy: { "/api": { target: "https://localhost:8443", secure: false } } },
});
