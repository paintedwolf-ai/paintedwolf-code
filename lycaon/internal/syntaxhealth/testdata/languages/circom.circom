pragma circom 2.0.0;
template Num2Bits(n) {
    signal input in; signal output out[n];
    var sum = 0; var e = 1;
    for (var i = 0; i < n; i++) {
        out[i] <-- (in >> i) & 1;
        out[i] * (out[i] - 1) === 0;
        if (i == 0 && n > 1 || e == 3) { sum += out[i] * e; } else { sum = sum + out[i] * e; }
        e = e + e;
    }
    var k = 0;
    while (k < n && e > 0) { k++; e = k > 3 ? 0 : 1; }
    sum === in;
}
template Both() {
    signal input a; signal input b; signal output c;
    component bits = Num2Bits(8);
    bits.in <== a;
    c <== a * b;
}
component main { public [a] } = Both();
