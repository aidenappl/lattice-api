package query

import "github.com/aidenappl/lattice-api/db"

// The stacks.stopped flag (migration 029, APL-677) records that an operator
// stopped the stack on purpose. It is deliberately outside stackColumns: if the
// migration has not applied, every stack query would fail on the unknown
// column, so only these two functions touch it and their callers treat an
// error as "not stopped".

// IsStackStopped reports whether the stack was stopped on purpose.
func IsStackStopped(engine db.Queryable, stackID int) (bool, error) {
	var stopped bool
	err := engine.QueryRow("SELECT stopped FROM stacks WHERE id = ?", stackID).Scan(&stopped)
	return stopped, err
}

// SetStackStopped records (or clears) the operator's stop intent.
func SetStackStopped(engine db.Queryable, stackID int, stopped bool) error {
	_, err := engine.Exec("UPDATE stacks SET stopped = ? WHERE id = ?", stopped, stackID)
	return err
}
