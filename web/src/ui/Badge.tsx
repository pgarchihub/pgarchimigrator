import type { ReactNode } from "react";

type Tone = "neutral" | "petrol" | "amber" | "coral" | "success";

const toneClasses: Record<Tone, string> = {
  neutral: "bg-neutral-100 text-neutral-700",
  petrol: "bg-primary-100 text-primary-800",
  amber: "bg-warn-100 text-warn-600",
  coral: "bg-danger-100 text-danger-600",
  success: "bg-primary-100 text-primary-700",
};

export function Badge({ tone = "neutral", children }: { tone?: Tone; children: ReactNode }) {
  return (
    <span
      className={[
        "inline-flex items-center rounded-full px-2 py-0.5 font-mono text-xs font-medium tracking-tight",
        toneClasses[tone],
      ].join(" ")}
    >
      {children}
    </span>
  );
}
