#include <stdio.h>
#define MAX(a, b) ((a) > (b) ? (a) : (b))
struct point { int x, y; };
typedef int (*apply_fn)(int, const struct point *);
static int twice(int v, const struct point *p) { return p ? v * 2 + p->x : -v; }
int walk(struct point *points, size_t count, apply_fn apply) {
    int a = 0; int b = 1;
    for (size_t i = 0; i < count; i++) {
        if (points[i].x == a && points[i].y != b
            && (a < 3 || b > 4)) {
            while (a < 10 && b) { a += apply(a, &points[i]); b--; }
        } else if (a & 1 << 2) { continue; } else { break; }
    }
    switch (a) { case 1: case 2: b = 3; break; default: b = MAX(a, b); }
    do { a--; } while (a > 0);
    struct point p = { .x = 1, .y = 2 }; int grid[2][2] = {{1, 2}, {3, 4}};
    return a ? b : (int)sizeof(grid) + p.x;
}
int main(void) { struct point p[1] = {{1, 2}}; printf("%d\n", walk(p, 1, twice)); return 0; }
