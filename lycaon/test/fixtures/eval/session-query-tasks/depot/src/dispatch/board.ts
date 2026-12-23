import { settle, weigh, Shipment } from "../freight/quote";
import { surcharge } from "../freight/surcharge";

export function pair(first: Shipment, second: Shipment): number[] {
  return [settle(first, 2), settle(second, 3)];
}

export function label(shipment: Shipment): string {
  return `${weigh(shipment)} kg, ${surcharge(shipment)} extra`;
}
