import type { ButtonHTMLAttributes } from "react";

type Props = ButtonHTMLAttributes<HTMLButtonElement> & { tone?: "primary" | "quiet" };

export function Button({ tone = "primary", className = "", ...rest }: Props) {
  return <button className={`btn btn-${tone} ${className}`.trim()} {...rest} />;
}
