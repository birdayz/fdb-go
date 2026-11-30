package exprshadow

// GuardStatements are statements for the EXISTS guards: each shape of the
// boundary, the position and the statement walks, and the quirks the parse
// tree's guards have.
var GuardStatements = func() []string {
	const sub = "EXISTS (SELECT 1 FROM t2 WHERE t2.fk = t1.id)"
	where := []string{
		sub, "NOT " + sub, "(" + sub + ")", "NOT (" + sub + ")", "((" + sub + "))", "NOT ((" + sub + "))", "NOT NOT " + sub, sub + " AND id > 1", "id > 1 AND NOT " + sub,
		sub + " OR id > 1", sub + " XOR id > 1", "id > 1", "id > 1 AND col1 < 5", "CASE WHEN " + sub + " THEN 1 ELSE 0 END = 1", "(" + sub + ") = true",
		"CASE WHEN " + sub + " THEN 1 ELSE 0 END + 1 > 1", "id > 0 AND (CASE WHEN " + sub + " THEN 1 ELSE 0 END = 1)", sub + " IS NULL", "(" + sub + ") IS NOT NULL",
		"(" + sub + ", 1) = (true, 1)", "[" + sub + "]", "abs(" + sub + ")", "coalesce(" + sub + ", true)", sub + " BETWEEN false AND true", "id BETWEEN 1 AND CASE WHEN " + sub + " THEN 2 END",
		// the nested scopes
		"(SELECT MAX(id) FROM t2 WHERE " + sub + ") > 5", "(SELECT MAX(id) FROM t2 WHERE CASE WHEN " + sub + " THEN 1 ELSE 0 END = 1) > 5", "id IN (SELECT id FROM t2 WHERE " + sub + ")",
		"CASE WHEN " + sub + " THEN 1 ELSE 0 END = 1 AND (SELECT MAX(id) FROM t2 WHERE " + sub + ") > 5", "(" + sub + ") AND (SELECT 1) > 0",
		// an IN is a boundary in every form: the list is not part of the query level
		"id IN (1, " + sub + ")", "id IN (1, 2)", "id NOT IN (CASE WHEN " + sub + " THEN 1 END, 2)", sub + " IN (true)", "(" + sub + ") IN (true, false)",
		"id IN (SELECT 1) AND " + sub, "id IN ?", "id IN xs", "id IN (?, ?)", "(" + sub + " AND id > 1) IN (true)", "id IN ((SELECT 1), 2)",
		"id IN (1, 2) AND (SELECT 1) > 0", "(SELECT id FROM t2 WHERE id IN (1, " + sub + ")) = 1", "id IN ((" + sub + "))",
		"id IN (SELECT id FROM t2) AND id IN (1, " + sub + ")", "CASE WHEN id IN (1, " + sub + ") THEN 1 END = 1",
		// scalar subqueries
		"id = (SELECT 1)", "(SELECT 1) = id", "(SELECT " + sub + ")", "(SELECT 1) AND " + sub, "((SELECT 1))", "NOT (SELECT 1)", "(SELECT 1) + 1 > 0", "abs((SELECT 1)) > 0",
		"CASE WHEN id > 1 THEN (SELECT 1) END = 1", "[(SELECT 1)] = [1]",
		// the subquery of an EXISTS is its own, and contains more
		"EXISTS (SELECT 1 FROM t2 WHERE id IN (SELECT 1))", "EXISTS (SELECT 1 FROM t2 WHERE (SELECT 1) > 0)", "EXISTS (SELECT 1 FROM t2 WHERE CASE WHEN " + sub + " THEN 1 END = 1)",
		"NOT EXISTS (SELECT 1 FROM t2 WHERE id IN (1, 2))", "EXISTS (SELECT 1 FROM (SELECT 1) x)", "EXISTS (SELECT 1 FROM t2 WHERE " + sub + ")",
	}
	var out []string
	for _, w := range where {
		out = append(out, "SELECT id FROM t1 WHERE "+w)
		out = append(out, "SELECT "+w+" FROM t1")
		out = append(out, "SELECT id FROM t1 GROUP BY "+w)
		out = append(out, "SELECT id FROM t1 JOIN t2 ON "+w)
		out = append(out, "SELECT id FROM t1 HAVING "+w)
		out = append(out, "SELECT id FROM t1 ORDER BY "+w)
		out = append(out, "DELETE FROM t1 WHERE "+w)
		out = append(out, "UPDATE t1 SET id = 1 WHERE "+w)
		out = append(out, "INSERT INTO t1 SELECT * FROM t2 WHERE "+w)
	}
	return append(out,
		"INSERT INTO t1 SELECT * FROM t2", "INSERT INTO t1 VALUES (1, 2)", "SELECT * FROM t1 UNION ALL SELECT * FROM t2 WHERE CASE WHEN "+sub+" THEN 1 END = 1",
		"WITH c AS (SELECT * FROM t2 WHERE CASE WHEN "+sub+" THEN 1 END = 1) SELECT * FROM c", "WITH c AS (SELECT * FROM t2 WHERE "+sub+") SELECT * FROM c",
		"SELECT * FROM (SELECT * FROM t2 WHERE CASE WHEN "+sub+" THEN 1 END = 1) x", "SELECT * FROM t1 WHERE id IN (SELECT id FROM t2 WHERE CASE WHEN "+sub+" THEN 1 END = 1)",
		"SELECT * FROM t1 WHERE (SELECT id FROM t2 WHERE CASE WHEN "+sub+" THEN 1 END = 1) = 1", "SELECT * FROM t1 WHERE EXISTS (SELECT 1 FROM t2 WHERE CASE WHEN "+sub+" THEN 1 END = 1)",
		"SELECT * FROM t1 WHERE NOT EXISTS (SELECT 1 FROM t2 WHERE CASE WHEN "+sub+" THEN 1 END = 1) AND id > 1",
		"INSERT INTO t1 SELECT * FROM t2 WHERE id IN (SELECT id FROM t3 WHERE CASE WHEN "+sub+" THEN 1 END = 1)",
		"INSERT INTO t1 SELECT * FROM t2 WHERE EXISTS (SELECT 1 FROM t3 WHERE CASE WHEN "+sub+" THEN 1 END = 1)",
		"INSERT INTO t1 SELECT * FROM t2 WHERE id IN (1, (SELECT 1 FROM t3 WHERE CASE WHEN "+sub+" THEN 1 END = 1))",
		"INSERT INTO t1 SELECT * FROM (SELECT * FROM t3 WHERE CASE WHEN "+sub+" THEN 1 END = 1) x",
		"INSERT INTO t1 SELECT * FROM t2 UNION ALL SELECT * FROM t3 WHERE CASE WHEN "+sub+" THEN 1 END = 1",
		"UPDATE t1 SET id = (SELECT 1 FROM t2 WHERE CASE WHEN "+sub+" THEN 1 END = 1)", "DELETE FROM t1 WHERE id IN (1, (SELECT 1 FROM t2 WHERE CASE WHEN "+sub+" THEN 1 END = 1))",
	)
}()
