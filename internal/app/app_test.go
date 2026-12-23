package app

import (
	"net"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// Every command builds the whole app, --help included. Opening the database
// there would apply pending migrations and hang while PostgreSQL is down.
func TestBuildingTheAppDoesNotOpenTheDatabase(t *testing.T) {
	db, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer db.Close()
	var dialed atomic.Bool
	go func() {
		for {
			conn, err := db.Accept()
			if err != nil {
				return
			}
			dialed.Store(true)
			conn.Close()
		}
	}()
	_, port, err := net.SplitHostPort(db.Addr().String())
	require.NoError(t, err)
	t.Setenv("POSTGRES_HOST", "127.0.0.1")
	t.Setenv("POSTGRES_PORT", port)
	t.Setenv("ADMISSION_MODE", "mapped_only")

	require.NoError(t, New().Err())
	require.False(t, dialed.Load())
}
