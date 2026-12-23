export interface Claim {
  loss: number;
  excess: number;
}

export function settle(claim: Claim): number {
  return Math.max(0, claim.loss - claim.excess);
}
