import { Claim, settle } from "./payout";

export function answer(claim: Claim): string {
  const amount = settle(claim);
  return amount > 0 ? `paid ${amount}` : "declined";
}

export function total(claims: Claim[]): number {
  return claims.reduce((sum, claim) => sum + settle(claim), 0);
}
