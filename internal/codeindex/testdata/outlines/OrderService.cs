using System;

namespace Shop.Orders
{
    /// <summary>class of orders</summary>
    [Serializable]
    public sealed class OrderService : IOrderService
    {
        private readonly ILogger _log = new Logger("x");

        public OrderService(ILogger log)
        {
            _log = log;
        }

        public int Count { get; set; }

        [HttpGet("{id}")]
        public async Task<Order?> FindAsync<T>(string id, CancellationToken ct = default)
        {
            if (id == null) throw new ArgumentNullException(nameof(id));
            foreach (var x in list)
            {
                Console.WriteLine(x);
            }
            return await _db.LoadAsync(id);
        }

        public int Total() => Sum(1);

        private class Nested
        {
            void Inner() { }
        }
    }

    public interface IOrderService
    {
        Task<Order?> FindAsync<T>(string id, CancellationToken ct);
    }

    public record Order(string Id, decimal Total);
    public enum State { Open, Closed }
}
