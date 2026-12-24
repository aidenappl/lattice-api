package dbquery

import "testing"

func TestClassify(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		ok   bool
	}{
		{"select", "SELECT * FROM users", true},
		{"lowercase trailing semicolon", "select 1;", true},
		{"leading comment", "-- hi\n/* x */ SELECT 1", true},
		{"show", "SHOW TABLES", true},
		{"describe", "DESCRIBE users", true},
		{"desc", "desc users", true},
		{"explain", "EXPLAIN SELECT 1", true},
		{"with", "WITH a AS (SELECT 1) SELECT * FROM a", true},
		{"semicolon in string", "SELECT ';DROP TABLE x' AS s", true},
		{"keyword in string", "SELECT 'for update' AS s", true},
		{"insert", "INSERT INTO t VALUES (1)", false},
		{"update", "update t set a=1", false},
		{"drop", "DROP TABLE t", false},
		{"set", "SET GLOBAL x=1", false},
		{"two statements", "SELECT 1; DELETE FROM t", false},
		{"comment hides second", "SELECT 1 -- x\n; DROP TABLE t", false},
		{"for update", "SELECT * FROM t FOR UPDATE", false},
		{"outfile", "SELECT * FROM t INTO OUTFILE '/tmp/x'", false},
		{"executable comment", "SELECT /*! 1; DROP TABLE t */ 1", false},
		{"sleep", "SELECT SLEEP(100)", false},
		{"empty", "  ;  ", false},
		{"unterminated", "SELECT 'abc", false},
		{"call", "CALL proc()", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Classify(tt.sql)
			if (err == nil) != tt.ok {
				t.Fatalf("Classify(%q) err=%v, want ok=%v", tt.sql, err, tt.ok)
			}
		})
	}
}

func TestClassifyStripsSemicolon(t *testing.T) {
	got, err := Classify("SELECT 1 ;  ")
	if err != nil || got != "SELECT 1" {
		t.Fatalf("got %q, %v", got, err)
	}
}
