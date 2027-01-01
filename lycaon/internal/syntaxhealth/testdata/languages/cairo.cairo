#[starknet::interface]
trait ICounter<TContractState> {
    fn get(self: @TContractState) -> u128;
    fn add(ref self: TContractState, by: u128);
}
#[derive(Copy, Drop)]
enum Kind { One: u32, Two }
fn pick(kind: Kind, limit: u32) -> u32 {
    let mut a: u32 = 0; let mut b: u32 = 1;
    while a < limit && b != 9 {
        if a == b && limit > 3
            || b == 4 {
            a = a + 2;
        } else if a > b { b += 1; } else { a += 1; }
    };
    let c = if a > 3 { 1 } else { 2 };
    match kind { Kind::One(x) => x + c, Kind::Two => { b } }
}
mod tests { use super::pick; }
