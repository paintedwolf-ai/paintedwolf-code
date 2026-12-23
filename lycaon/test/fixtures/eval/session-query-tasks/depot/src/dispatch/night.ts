import { settle as closeOut, route, Shipment } from "../freight/quote";

export function nightRun(shipments: Shipment[]): number {
  return shipments
    .filter((shipment) => route(shipment) === "road")
    .reduce((sum, shipment) => sum + closeOut(shipment, 4), 0);
}
