import { createOrder } from "../src/domain/orders";

for (let i = 0; i < 20; i++) {
  await createOrder({ customerId: `cus_${i}`, items: [{ sku: "TSHIRT-M", qty: 1 }] });
}
console.log("seeded 20 orders");
