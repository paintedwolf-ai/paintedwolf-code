import * as dispatch from "../dispatch";
import { Shipment } from "../freight/quote";
import { Tariff } from "../ledger/tariff";

export function price(shipment: Shipment): number {
  const tariff = new Tariff();
  return dispatch.settle(shipment, 5) + tariff.legacySurcharge(shipment.zone);
}
