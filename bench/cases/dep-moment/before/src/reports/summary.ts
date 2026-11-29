import { endOfMonth, isWithinInterval, parseISO, startOfMonth } from "date-fns";
import type { Invoice } from "../invoices/due-date";

export function monthTotal(invoices: Invoice[], month: Date): number {
  const interval = { start: startOfMonth(month), end: endOfMonth(month) };
  return invoices
    .filter((inv) => isWithinInterval(parseISO(inv.dueAt), interval))
    .reduce((sum, inv) => sum + inv.total, 0);
}
