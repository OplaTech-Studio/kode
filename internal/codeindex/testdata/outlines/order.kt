package shop

import x.y

@Serializable
data class Order(val id: String, val total: Int)

sealed interface State {
    object Open : State
}

class Service(
    private val db: Db,
) : Base() {
    val x = listOf(1)

    override suspend fun <T> find(id: String): Order? {
        if (id.isEmpty()) return null
        return db.load(id)
    }

    fun total() = items.sumOf { it.total }

    companion object {
        fun create(): Service = Service(Db())
    }
}

fun String.shout(): String = uppercase()

fun main() {
    println("hi")
}
