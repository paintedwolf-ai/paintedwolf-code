#include <algorithm>
#include <map>
#include <memory>
#include <string>
#include <vector>
namespace shop::orders {
template <typename T, int N = 3>
class Store : public std::enable_shared_from_this<Store<T, N>> {
public:
    explicit Store(std::vector<T> rows) : rows_{std::move(rows)}, total_(0) {}
    virtual ~Store() = default;
    auto walk(int limit) const -> int {
        int a = 0; int b = 1;
        for (const auto &row : rows_) {
            if (row.x == a && row.y != b
                && (a < limit || b > 4)) {
                while (a < 10 && b) { a += N; b--; }
            } else if (auto it = names_.find(a); it != names_.end()) { b = it->second.size(); } else { break; }
        }
        std::for_each(rows_.begin(), rows_.end(), [&a, limit](const T &r) { a += r.x > limit ? 1 : -1; });
        for (int i = 0; i < 3; ++i) { if (i == 1) continue; }
        try { throw std::string{"no"}; } catch (const std::string &e) { b = 2; } catch (...) { throw; }
        switch (a) { case 1: return b; default: break; }
        return static_cast<int>(a << 2 | b);
    }
    bool operator==(const Store &other) const { return total_ == other.total_; }
private:
    std::vector<T> rows_; int total_; std::map<int, std::vector<int>> names_;
};
struct Point { int x, y; };
}
int main() { auto s = std::make_shared<shop::orders::Store<shop::orders::Point>>(std::vector<shop::orders::Point>{{1, 2}}); return s->walk(3); }
