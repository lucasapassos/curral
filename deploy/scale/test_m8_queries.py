"""Cross-check the closed forms against SQL over independently built rows."""

from contextlib import closing
import sqlite3
import unittest

from m8_queries import cases, statements


class M8QueriesTest(unittest.TestCase):
    def test_scalar_queries(self):
        # Exercise aligned cycles, incomplete amount groups, and all four
        # possible customer-cycle tails with a non-aligned dimension size.
        for rows in (4096, 4100, 4101, 4102, 4103, 8191):
            with self.subTest(rows=rows), closing(sqlite3.connect(":memory:")) as db:
                customers = rows // 4
                db.execute("CREATE TABLE customers(customer_id BIGINT, weight BIGINT)")
                db.executemany("INSERT INTO customers VALUES (?, ?)",
                               ((i, i + 1) for i in range(customers)))
                db.execute("CREATE TABLE orders(id BIGINT, amount BIGINT, customer_id BIGINT)")
                db.executemany("INSERT INTO orders VALUES (?, ?, ?)",
                               ((i, i % 64 or None, i % customers or None)
                                for i in reversed(range(rows))))
                queries = cases(rows)
                self.assertEqual(set(queries), {"join", "sort", "window", "distinct"})
                for name, (sql, expected) in queries.items():
                    with self.subTest(case=name):
                        self.assertTrue(sql.startswith("SELECT "))
                        self.assertIn("scale.main.orders", sql)
                        # SQLite has only a two-part table namespace.
                        result = db.execute(sql.replace("scale.main.", "main."))
                        self.assertEqual([col[0] for col in result.description], ["answer"])
                        self.assertEqual(result.fetchall(), [(expected,)])

    def test_setup_and_large_expectations(self):
        for rows in (4096, 19_999_999, 20_000_000):
            with self.subTest(rows=rows):
                orders, customers = statements(rows)
                self.assertTrue(orders.startswith("CREATE TABLE scale.main.orders AS "))
                self.assertTrue(customers.startswith("CREATE TABLE scale.main.customers AS "))
                self.assertIn(f"range({rows})", orders)
                self.assertIn(f"range({rows // 4})", customers)
                for sql, expected in cases(rows).values():
                    self.assertNotIn("range(", sql.lower())
                    self.assertIs(type(expected), int)
                    self.assertGreater(expected, 0)
                    self.assertLess(expected, 1 << 63)

    def test_invalid_sizes(self):
        for build in (cases, statements):
            for size in (4095, 20_000_001, True, 4096.0, "4096"):
                with self.subTest(build=build.__name__, size=size), self.assertRaises(ValueError):
                    build(size)
