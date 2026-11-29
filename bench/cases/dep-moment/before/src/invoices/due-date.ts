import { differenceInCalendarDays, format, parseISO } from "date-fns";

export interface Invoice {
  id: string;
  customerId: string;
  dueAt: string; // ISO 8601 from the API, always UTC
  total: number;
  paidAt?: string;
}

export function dueLabel(invoice: Invoice, today: Date = new Date()): string {
  if (invoice.paidAt) return `Paid ${format(parseISO(invoice.paidAt), "d MMM")}`;
  const due = parseISO(invoice.dueAt);
  const days = differenceInCalendarDays(due, today);
  if (days < 0) return `Overdue since ${format(due, "d MMM")}`;
  if (days === 0) return "Due today";
  return `Due ${format(due, "d MMM yyyy")}`;
}
