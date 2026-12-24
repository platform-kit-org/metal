package etcdbackuptest

import (
	"testing"

	"filippo.io/age"
	"github.com/stretchr/testify/require"
)

// ClassicIdentity returns a new classic (X25519) age identity. A policy may
// name classic keys, so the tests of the backup path use them, although age
// marks them as deprecated in favor of its post-quantum keys.
func ClassicIdentity(t testing.TB) *age.X25519Identity {
	t.Helper()
	id, err := age.GenerateX25519Identity() //nolint:staticcheck // SA1019: classic keys on purpose, see above
	require.NoError(t, err)
	return id
}
