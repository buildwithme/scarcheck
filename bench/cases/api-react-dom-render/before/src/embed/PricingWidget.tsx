export function PricingWidget({ plan }: { plan: string }) {
  return (
    <section className="pricing-widget">
      <h2>{plan}</h2>
      <a href={`/signup?plan=${encodeURIComponent(plan)}`}>Start free trial</a>
    </section>
  );
}
