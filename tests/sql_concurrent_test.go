package tests

import (
	"fmt"
	"net"
	"sync"
	"testing"
)

// mustExec runs sql on conn from the test goroutine and fails the test
// unless every statement succeeds.
func mustExec(t *testing.T, conn net.Conn, sql string) []QueryResult {
	t.Helper()
	res, err := sendQuery(conn, sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	for _, r := range res {
		if r.Err != nil {
			t.Fatalf("%s: %v", sql, r.Err)
		}
	}
	return res
}

// runConcurrentClients opens one connection per worker on pgAddr, selects
// db on it, and runs fn on it concurrently. fn runs outside the test
// goroutine, so it must report failures with t.Errorf, not t.Fatal.
func runConcurrentClients(t *testing.T, pgAddr, db string, workers int, fn func(id int, conn net.Conn)) {
	t.Helper()
	var wg sync.WaitGroup
	for id := 1; id <= workers; id++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := net.Dial("tcp", pgAddr)
			if err != nil {
				t.Errorf("worker %d TCP connection failed: %v", id, err)
				return
			}
			defer conn.Close()
			if err := handshake(conn); err != nil {
				t.Errorf("worker %d handshake failed: %v", id, err)
				return
			}
			if res, err := sendQuery(conn, "USE "+db+";"); err != nil || len(res) == 0 || res[0].Err != nil {
				t.Errorf("worker %d USE failed: err=%v, res=%+v", id, err, res)
				return
			}
			fn(id, conn)
		}()
	}
	wg.Wait()
}

// TestSQLConcurrent_MultipleClients verifies concurrent client connections executing isolated statements against the wire server daemon.
func TestSQLConcurrent_MultipleClients(t *testing.T) {
	initConn, pgAddr, cleanup := setupIntegrationServer(t)
	defer cleanup()

	performHandshake(t, initConn)
	mustExec(t, initConn, "CREATE DATABASE concurrent_db; USE concurrent_db;")
	mustExec(t, initConn, "CREATE TABLE client_log (client_id INT PRIMARY KEY, tag VARCHAR(20));")

	runConcurrentClients(t, pgAddr, "concurrent_db", 5, func(id int, conn net.Conn) {
		insertSQL := fmt.Sprintf("INSERT INTO client_log VALUES (%d, 'worker-%d');", id, id)
		insertRes, err := sendQuery(conn, insertSQL)
		if err != nil || len(insertRes) == 0 || insertRes[0].Err != nil {
			t.Errorf("worker %d INSERT failed: err=%v, res=%+v", id, err, insertRes)
			return
		}

		selectSQL := fmt.Sprintf("SELECT tag FROM client_log WHERE client_id = %d;", id)
		selectRes, err := sendQuery(conn, selectSQL)
		if err != nil || len(selectRes) == 0 || selectRes[0].Err != nil || len(selectRes[0].Rows) != 1 {
			t.Errorf("worker %d SELECT failed: err=%v, res=%+v", id, err, selectRes)
			return
		}

		expectedTag := fmt.Sprintf("worker-%d", id)
		if selectRes[0].Rows[0][0] != expectedTag {
			t.Errorf("worker %d expected tag %s, received %s", id, expectedTag, selectRes[0].Rows[0][0])
		}
	})

	res := mustExec(t, initConn, "SELECT client_id FROM client_log;")
	if len(res[0].Rows) != 5 {
		t.Errorf("expected 5 rows after the concurrent inserts, got %d", len(res[0].Rows))
	}
}

// TestSQLConcurrent_ConflictingInserts has every client insert the same
// primary key at once. Exactly one insert may win; every other one must fail
// with unique_violation, and the table must end up with a single row.
func TestSQLConcurrent_ConflictingInserts(t *testing.T) {
	initConn, pgAddr, cleanup := setupIntegrationServer(t)
	defer cleanup()

	performHandshake(t, initConn)
	mustExec(t, initConn, "CREATE DATABASE conflict_db; USE conflict_db;")
	mustExec(t, initConn, "CREATE TABLE slots (id INT PRIMARY KEY, owner INT);")

	const workers = 8
	var mu sync.Mutex
	won, lost := 0, 0
	runConcurrentClients(t, pgAddr, "conflict_db", workers, func(id int, conn net.Conn) {
		res, err := sendQuery(conn, fmt.Sprintf("INSERT INTO slots VALUES (1, %d);", id))
		if err != nil || len(res) == 0 {
			t.Errorf("worker %d INSERT transport failure: err=%v, res=%+v", id, err, res)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case res[0].Err == nil:
			won++
		case res[0].SQLState == "23505":
			lost++
		default:
			t.Errorf("worker %d INSERT failed with SQLSTATE %s, want 23505: %v", id, res[0].SQLState, res[0].Err)
		}
	})

	if won != 1 || won+lost != workers {
		t.Errorf("expected exactly 1 winning insert and %d unique violations, got %d and %d", workers-1, won, lost)
	}
	res := mustExec(t, initConn, "SELECT id, owner FROM slots;")
	if len(res[0].Rows) != 1 {
		t.Errorf("expected a single row, got %v", res[0].Rows)
	}
}
