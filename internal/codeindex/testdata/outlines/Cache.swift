import Foundation

public protocol Store: AnyObject {
    func load(id: String) async throws -> Item?
}

@MainActor
final class Cache<Key: Hashable>: Store {
    private var items: [Key: Item] = [:]

    init?(size: Int) {
        guard size > 0 else { return nil }
    }

    class func shared() -> Cache { Cache(size: 1)! }

    func load(id: String) async throws -> Item? {
        if let x = find(id) { return x }
        return nil
    }

    struct Entry { let a: Int }
}

extension Cache where Key == String {
    static func == (a: Cache, b: Cache) -> Bool { true }
}

func helper(_ x: Int) {}
