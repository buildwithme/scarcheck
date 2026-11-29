import { Parser } from "expr-eval";

const parser = new Parser({ operators: { assignment: false, fndef: false } });

export type Context = Record<string, number | boolean>;

export function compile(expression: string): (ctx: Context) => boolean {
  const expr = parser.parse(expression);
  return (ctx) => Boolean(expr.evaluate(ctx));
}
