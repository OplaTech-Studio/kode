package shop;

import java.util.List;

/** class of orders */
@Service("orders")
@RequestMapping(path = "/orders", produces = "application/json")
public class OrderService<T extends Order> extends Base implements Closeable {
    private final Repo repo = new Repo();

    @Autowired
    public OrderService(Repo repo) {
        this.repo = repo;
    }

    @Override
    @Transactional(readOnly = true)
    public List<Order> find(
            String id,
            int limit) throws IOException {
        if (limit > 0) {
            return repo.load(id);
        }
        return List.of();
    }

    abstract int total();

    enum State {
        OPEN, CLOSED;

        boolean done() { return this == CLOSED; }
    }

    interface Listener { void changed(Order o); }
}

record Point(int x, int y) {
    Point { check(x); }
}

@interface Audited { String value() default ""; }
