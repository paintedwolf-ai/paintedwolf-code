export class Tariff {
  private open = true;

  legacySurcharge(zone: number): number {
    return zone * 7;
  }

  settle(): void {
    this.open = false;
  }

  close(): boolean {
    this.settle();
    return this.open;
  }
}
