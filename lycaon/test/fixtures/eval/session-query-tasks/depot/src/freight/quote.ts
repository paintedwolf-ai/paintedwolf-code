export interface Shipment {
  kilos: number;
  zone: number;
}

export function weigh(shipment: Shipment): number {
  return Math.ceil(shipment.kilos);
}

export function route(shipment: Shipment): string {
  return shipment.zone > 3 ? "air" : "road";
}

export function settle(shipment: Shipment, rate: number): number {
  return weigh(shipment) * rate;
}
