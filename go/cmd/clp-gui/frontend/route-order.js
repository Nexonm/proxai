// Display exactly the daemon's Smart selection order. Disabled AWG and routes
// saved for other exits stay visible at the end, never auto-selected by the UI.
export function orderRouteRows(rows, mode, smartOrder, checks) {
  if (mode === "smart" && smartOrder?.length) {
    const ranks = new Map(smartOrder.map((name, i) => [name, i]));
    const rank = (r) => ranks.get(r.name) ?? Infinity;
    return [...rows].sort((a, b) => rank(a) - rank(b));
  }
  if (mode !== "latency") return rows;
  const ping = (r) => (checks[r.name]?.ok ? checks[r.name].pingMs : Infinity);
  return [...rows].sort((a, b) => ping(a) - ping(b));
}
