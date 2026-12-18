// Archi Design v1 — Tailwind preset. Maps the tokens in tokens.css to
// Tailwind names, so that `bg-primary-500`, `text-neutral-700` and
// `bg-surface` follow the family theme. Import tokens.css once in the
// product's CSS.
//
//   import archi from "./archi-design/tailwind-preset.js";
//   export default { presets: [archi], content: [...] };

const stops = [50, 100, 200, 300, 400, 500, 600, 700, 800, 900, 950];
const ramp = (name) =>
  Object.fromEntries(stops.map((stop) => [stop, `rgb(var(--archi-${name}-${stop}) / <alpha-value>)`]));
const token = (name) => `rgb(var(--archi-${name}) / <alpha-value>)`;

export default {
  theme: {
    extend: {
      colors: {
        primary: ramp("primary"),
        neutral: ramp("neutral"),
        ok: ramp("ok"),
        warn: ramp("warn"),
        danger: ramp("danger"),
        page: token("page"),
        surface: token("surface"),
        "on-primary": token("on-primary"),
        "on-danger": token("on-danger"),
      },
      fontFamily: {
        sans: "var(--archi-font-sans)",
        mono: "var(--archi-font-mono)",
      },
    },
  },
};
