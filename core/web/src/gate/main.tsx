import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import "../styles.css";
import { GateApp } from "./GateApp";

createRoot(document.getElementById("root")!).render(
  <StrictMode>
    <GateApp />
  </StrictMode>,
);
