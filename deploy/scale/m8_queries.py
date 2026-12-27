"""Synthetic M8 inputs for an attached DuckDB catalog named scale.

For n orders and m = floor(n/4) customers, all columns are BIGINT. Orders
have zero-based IDs, amounts cycling through NULL, 1, ..., 63 and customer
keys cycling through NULL, 1, ..., m-1. Customer zero has no matches. Each
other key occurs in both halves of the ID range, as do all 16 window groups.

Fixed-width payload estimates before validity bits, compression, framing,
hash tables or sort buffers: orders 24n bytes, customers 16m (560 MB total
at 20M). A projected join reads 16n + 16m, sort and window each read 16n,
distinct reads 8n. These are logical input sizes. Physical files, spill
and network traffic depend on encoding, placement and execution strategy.
"""


def _customers(rows: int) -> int:
    if type(rows) is not int or not 4096 <= rows <= 20_000_000:
        raise ValueError("rows must be an integer from 4096 through 20000000")
    return rows // 4


def statements(rows: int) -> list[str]:
    """Trusted setup only. The query endpoint receives just the SELECTs."""
    customers = _customers(rows)
    return [
        "CREATE TABLE scale.main.orders AS "
        "SELECT i AS id, NULLIF(i % 64, 0) AS amount, "
        f"NULLIF(i % {customers}, 0) AS customer_id FROM range({rows}) AS src(i)",
        "CREATE TABLE scale.main.customers AS "
        f"SELECT i AS customer_id, i + 1 AS weight FROM range({customers}) AS src(i)",
    ]


def _weighted_total(rows: int, customers: int) -> int:
    # Within each customer cycle and amount residue, weights increase by 64.
    # Skip the null customer at the start of each cycle.
    total = 0
    for start in range(0, rows, customers):
        end = min(rows, start + customers)
        for key in range(1, 65):
            count = len(range(start + key, end, 64))
            weights = count * (key + 1) + 64 * count * (count - 1) // 2
            total += ((start + key) % 64) * weights
    return total


def _middle_id(rows: int) -> int:
    # Walk the sorted tie groups. NULL sorts last, beyond the middle.
    offset = rows // 2
    for amount in range(1, 64):
        ids = range(amount, rows, 64)
        if offset < len(ids):
            return ids[offset]
        offset -= len(ids)
    raise AssertionError("middle row outside non-null amounts")


def _window_total(rows: int) -> int:
    # Each amount contributes to its own prefix and every later prefix in
    # the same group. Advancing 64 IDs removes four such contributions.
    total = 0
    for amount in range(1, 64):
        count = len(range(amount, rows, 64))
        prefixes = len(range(amount, rows, 16))
        total += amount * (count * prefixes - 4 * count * (count - 1) // 2)
    return total


def cases(rows: int) -> dict[str, tuple[str, int]]:
    """Return scalar queries and exact expectations using bounded arithmetic.

    Even loose bounds of 63*n*m for the join and 63*n*n for the window
    fit signed BIGINT throughout the supported range.
    """
    customers = _customers(rows)
    return {
        "join": (
            "SELECT CAST(SUM(o.amount * c.weight) AS BIGINT) AS answer "
            "FROM scale.main.orders AS o JOIN scale.main.customers AS c "
            "ON o.customer_id = c.customer_id",
            _weighted_total(rows, customers),
        ),
        "sort": (
            "SELECT id AS answer FROM scale.main.orders "
            f"ORDER BY amount ASC NULLS LAST, id ASC LIMIT 1 OFFSET {rows // 2}",
            _middle_id(rows),
        ),
        "window": (
            "SELECT CAST(SUM(running_total) AS BIGINT) AS answer FROM ("
            "SELECT SUM(amount) OVER (PARTITION BY id % 16 ORDER BY id "
            "ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS running_total "
            "FROM scale.main.orders) AS prefixes",
            _window_total(rows),
        ),
        "distinct": (
            "SELECT COUNT(DISTINCT customer_id) AS answer FROM scale.main.orders",
            customers - 1,
        ),
    }
