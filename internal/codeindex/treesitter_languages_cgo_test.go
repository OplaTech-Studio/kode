//go:build cgo

package codeindex_test

import "testing"

func TestTreeSitterOutlines(t *testing.T) {
	t.Parallel()

	checkOutlines(t, map[string]string{
		"OrderService.java": `outline: OrderService.java (java, 42 lines, 12 symbols)
  L6-36     public class OrderService<T extends Order> extends Base implements Closeable
    L11-14    public OrderService(Repo repo)
    L16-25    public List<Order> find( String id, int limit) throws IOException
    L27       abstract int total()
    L29-33    enum State
    L32       boolean done()
    L35       interface Listener
    L35       void changed(Order o)
  L38-40    record Point(int x, int y)
    L39       Point
  L42       @interface Audited
    L42       String value() default ""`,
		"shapes.h": `outline: shapes.h (c, 36 lines, 8 symbols)
  L5        #define AREA(w, h)
  L11-13    struct point
  L15-17    struct shape_t
  L19       typedef int (*visitor)(shape_t *)
  L21       enum color
  L23       struct point origin(void)
  L25       int area(const shape_t *s, int scale)
  L27-30    static inline char *name(struct point *p)`,
	})
}
