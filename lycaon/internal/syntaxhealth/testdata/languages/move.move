module shop::orders {
    use std::vector;
    const LIMIT: u64 = 3;
    struct Point has copy, drop, store { x: u64, y: u64 }
    struct Store<T: copy + drop> has key { rows: vector<T>, total: u64 }
    public fun make(x: u64, y: u64): Point { Point { x, y } }
    public entry fun walk(account: &signer, limit: u64) acquires Counter {
        let a = 0; let b = 1;
        while (a < limit && b != 9) {
            if (a == b && limit > 3
                || b == 4) {
                a = a + 2;
            } else if (a > b) { b = b + 1; } else { a = a + 1; };
        };
        let c = if (a > 3) { 1 } else { 2 };
        loop { if (c > 0) break; };
        assert!(c > 0, 1);
        let counter = borrow_global_mut<Counter>(@shop);
        counter.n = counter.n + c;
    }
    struct Counter has key { n: u64 }
    #[test]
    fun kept() { let p = make(1, 2); let Point { x, y: _ } = p; assert!(x == 1, 0); }
}
