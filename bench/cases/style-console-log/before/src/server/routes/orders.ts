import type { FastifyInstance } from "fastify";
import { log } from "../log";
import { createOrder, type NewOrder } from "../../domain/orders";

export async function orderRoutes(app: FastifyInstance) {
  app.post<{ Body: NewOrder }>("/orders", async (req, reply) => {
    const order = await createOrder(req.body);
    log.info({ orderId: order.id, reqId: req.id }, "order created");
    return reply.code(201).send(order);
  });
}
