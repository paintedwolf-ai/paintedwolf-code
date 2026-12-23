import { route, Shipment } from "./quote";

// Replaced by surcharge(). legacySurcharge(shipment) charged every zone the same.
export function legacySurcharge(shipment: Shipment): number {
  return shipment.zone * 10;
}

export function surcharge(shipment: Shipment): number {
  return route(shipment) === "air" ? 45 : 5;
}
