#include <vector>
// class NotThis {
namespace app {

template <typename T>
class Cache : public Base<T> {
 public:
  explicit Cache(int size) : size_(size), items_(size) {}
  ~Cache();
  const T* find(const std::string& key) const;
  static void reset(
      int a,
      int b) {
    clear(a);
    if (b) { helper(b); }
  }
  int size_ = 0;
};

class Forward;
enum class Color { Red, Green };

struct Point { int x; int y; };

template <typename T>
const T* Cache<T>::find(const std::string& key) const {
  for (auto& i : items_) {
    use(i);
  }
  return nullptr;
}

Cache::~Cache() {}

}  // namespace app

int main(int argc, char** argv) {
  std::vector<int> v(10);
  return run(argc);
}
