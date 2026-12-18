import archi from "./src/archi-design/tailwind-preset.js";

// Colours and fonts come from Archi Design (src/archi-design, copied from
// core/archi-design): primary, neutral, ok, warn and danger follow the
// pgArchiHub theme here and the ArchiOrbitLabs theme inside ArchiConsole.
/** @type {import('tailwindcss').Config} */
export default {
  presets: [archi],
  content: ["./index.html", "./src/**/*.{ts,tsx}"],
  plugins: [],
};
