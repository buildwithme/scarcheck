const { receiptLines, vatLine } = require("./templates");

const order = {
  currency: "EUR",
  netCents: 10000,
  vatRate: 0.21,
  lines: [{ title: "Pro plan", qty: 1, unitCents: 10000 }],
};

describe("receipt", () => {
  it("renders one line per item", () => {
    expect(receiptLines(order)).toEqual([{ label: "Pro plan × 1", amount: "€100.00" }]);
  });

  it("renders the receipt with VAT lines", () => {
    expect(vatLine(order)).toEqual({ label: "VAT 21%", amount: "€21.00" });
  });
});
