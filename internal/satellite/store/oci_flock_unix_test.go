//go:build unix

package store

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLockLayoutRejectsSecondHolder(t *testing.T) {
	root := t.TempDir()
	first, err := lockLayout(root)
	require.NoError(t, err)

	second, err := lockLayout(root)
	require.Nil(t, second)
	require.ErrorIs(t, err, syscall.EWOULDBLOCK)
	require.ErrorContains(t, err, "in use by another satellite")
	require.ErrorContains(t, err, "--registry-data-dir")

	// Closing the holder frees the layout for the next opener.
	require.NoError(t, first.Close())
	third, err := lockLayout(root)
	require.NoError(t, err)
	require.NoError(t, third.Close())
}

func TestLockLayoutCreatesMissingRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "a", "b")
	lock, err := lockLayout(root)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Close() })
	require.FileExists(t, filepath.Join(root, ".lock"))
}

func TestLockLayoutReportsCreateRootFailure(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))

	lock, err := lockLayout(filepath.Join(file, "oci"))
	require.Nil(t, lock)
	require.ErrorContains(t, err, "create OCI store root")
}

func TestLockLayoutReportsOpenFailure(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".lock"), 0o700))

	lock, err := lockLayout(root)
	require.Nil(t, lock)
	require.ErrorContains(t, err, "open OCI store lock")
}

func TestNewOCIStoreRefusesLayoutHeldByAnotherStore(t *testing.T) {
	root := t.TempDir()
	first, err := NewOCIStore(root)
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.lock.Close() })

	// A staging copy the first store may still be writing into.
	stage := filepath.Join(root, ".stage", "copy-live")
	require.NoError(t, os.MkdirAll(stage, 0o755))

	second, err := NewOCIStore(root)
	require.Nil(t, second)
	require.ErrorIs(t, err, syscall.EWOULDBLOCK)
	require.DirExists(t, stage, "a refused opener must not clear the holder's staging copies")
}

func TestNewOCIStoreReleasesLockWhenStageCleanupFails(t *testing.T) {
	root := t.TempDir()
	// .stage as a file makes the stale-stage scan fail with ENOTDIR.
	stagePath := filepath.Join(root, ".stage")
	require.NoError(t, os.WriteFile(stagePath, nil, 0o600))

	store, err := NewOCIStore(root)
	require.Nil(t, store)
	require.ErrorContains(t, err, "read OCI staging directory")

	require.NoError(t, os.Remove(stagePath))
	retry, err := NewOCIStore(root)
	require.NoError(t, err, "a failed open must not leave the layout locked")
	require.NoError(t, retry.lock.Close())
}

func TestNewOCIStoreReleasesLockWhenLayoutIsInvalid(t *testing.T) {
	root := t.TempDir()
	indexPath := filepath.Join(root, "index.json")
	require.NoError(t, os.WriteFile(indexPath, []byte("not json"), 0o600))

	store, err := NewOCIStore(root)
	require.Nil(t, store)
	require.ErrorContains(t, err, "open OCI store at")

	require.NoError(t, os.Remove(indexPath))
	retry, err := NewOCIStore(root)
	require.NoError(t, err, "a failed open must not leave the layout locked")
	require.NoError(t, retry.lock.Close())
}
