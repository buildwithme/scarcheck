const { formatMoney } = require("./money");

function receiptLines(order) {
  return order.lines.map((l) => ({
    label: `${l.title} × ${l.qty}`,
    amount: formatMoney(l.unitCents * l.qty, order.currency),
  }));
}

function vatLine(order) {
  const vat = Math.round(order.netCents * order.vatRate);
  return { label: `VAT ${Math.round(order.vatRate * 100)}%`, amount: formatMoney(vat, order.currency) };
}

module.exports = { receiptLines, vatLine };
