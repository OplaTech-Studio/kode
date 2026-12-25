package codeindex_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

// outlineOf is the outline of a file in testdata/outlines.
func outlineOf(t *testing.T, name string) string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("testdata", "outlines", name))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := codeindex.ParseFile(context.Background(), "", name, src)
	if err != nil {
		t.Fatal(err)
	}
	return codeindex.FormatOutline(name, parsed)
}

func checkOutlines(t *testing.T, want map[string]string) {
	t.Helper()
	for name, outline := range want {
		if got := outlineOf(t, name); got != outline {
			t.Errorf("got\n%s\nwant\n%s", got, outline)
		}
	}
}

// These come out the same with and without cgo.
func TestOutlinesOfOtherLanguages(t *testing.T) {
	t.Parallel()

	checkOutlines(t, map[string]string{
		"Cache.swift": `outline: Cache.swift (swift, 29 lines, 10 symbols)
  L3-5      public protocol Store: AnyObject
    L4        func load(id: String) async throws -> Item?
  L8-23     final class Cache<Key: Hashable>: Store
    L11-13    init?(size: Int)
    L15       class func shared() -> Cache
    L17-20    func load(id: String) async throws -> Item?
    L22       struct Entry
  L25-27    extension Cache where Key == String
    L26       static func == (a: Cache, b: Cache) -> Bool
  L29       func helper(_ x: Int)`,
		"Order.php": `outline: Order.php (php, 26 lines, 6 symbols)
  L4-19     abstract class Order extends Model implements Countable
    L8-11     public function __construct(private string $id)
    L13       abstract protected function total(): int
    L15-18    public static function &find(string $id): ?self
  L21       interface HasTotal
  L23-26    function helper(int $a): void`,
		"OrderService.cs": `outline: OrderService.cs (csharp, 44 lines, 10 symbols)
  L7-35     public sealed class OrderService : IOrderService
    L11-14    public OrderService(ILogger log)
    L19-27    public async Task<Order?> FindAsync<T>(string id, CancellationToken ct = default)
    L29       public int Total() => Sum(1)
    L31-34    private class Nested
    L33       void Inner()
  L37-40    public interface IOrderService
    L39       Task<Order?> FindAsync<T>(string id, CancellationToken ct)
  L42       public record Order(string Id, decimal Total)
  L43       public enum State`,
		"cache.cpp": `outline: cache.cpp (cpp, 40 lines, 10 symbols)
  L6-18     class Cache : public Base<T>
    L8        explicit Cache(int size) : size_(size), items_(size)
    L9        ~Cache()
    L10       const T* find(const std::string& key) const
    L11-16    static void reset( int a, int b)
  L21       enum class Color
  L23       struct Point
  L26-31    const T* Cache<T>::find(const std::string& key) const
  L33       Cache::~Cache()
  L37-40    int main(int argc, char** argv)`,
		"main.tf": `outline: main.tf (hcl, 18 lines, 4 symbols)
  L2-4      terraform
  L6        variable "region"
  L8-14     resource "aws_instance" "web"
  L16-18    locals`,
		"order.kt": `outline: order.kt (kotlin, 33 lines, 9 symbols)
  L6        data class Order(val id: String, val total: Int)
  L8-10     sealed interface State
    L9        object Open : State
  L12-27    class Service( private val db: Db, ) : Base()
    L17-20    override suspend fun <T> find(id: String): Order?
    L22       fun total() = items.sumOf
    L25       fun create(): Service = Service(Db())
  L29       fun String.shout(): String = uppercase()
  L31-33    fun main()`,
		"order.rb": `outline: order.rb (ruby, 30 lines, 8 symbols)
  L2-26     module Shop
    L3-25     class Order < ApplicationRecord
    L6-8      def self.open?(id)
    L10-14    def total
    L16       private def secret; end
    L19       def build(a = 1) = new(a)
    L22-24    def ==(other)
  L28-30    def helper`,
	})
}

// An index made by a kode that did not know the language of a file has it as
// plain text, and the file itself has not changed since.
func TestSyncReadsFilesOfANewLanguageAgain(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repo := t.TempDir()
	writeTree(t, repo, map[string]string{"A.java": "class A {\n  void run() {}\n}\n", "main.go": "package main\n\nfunc main() {}\n"})
	db := sqlite.NewLazy(filepath.Join(t.TempDir(), "state.db"), codeindex.Migrations())
	defer func() { _ = db.Close() }()
	idx, _ := newTestIndexer(t, codeindex.NewStore(db), repo, codeindex.IndexerOptions{})
	if _, err := idx.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	conn, err := db.DB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, old := range []string{`DELETE FROM code_symbols WHERE content_id = (SELECT id FROM code_contents WHERE rel_path = 'A.java');`, `UPDATE code_contents SET language = 'text' WHERE rel_path = 'A.java';`} {
		if _, err := conn.ExecContext(ctx, old); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []int{1, 0} {
		if stats, err := idx.Sync(ctx); err != nil || stats.ParsedFiles != want {
			t.Errorf("parsed %d files, want %d, %v", stats.ParsedFiles, want, err)
		}
	}
	var symbols int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM code_symbols JOIN code_contents ON id = content_id WHERE rel_path = 'A.java';`).Scan(&symbols); err != nil || symbols != 2 {
		t.Errorf("the index holds %d symbols of A.java, want 2, %v", symbols, err)
	}
}
