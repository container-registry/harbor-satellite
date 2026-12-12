package policy

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMatchPatternSingleStar(t *testing.T) {
	ok, err := MatchPattern("library/*", "library/nginx:latest")
	require.NoError(t, err)
	require.True(t, ok)

	ok, err = MatchPattern("library/*", "library/internal/nginx:latest")
	require.NoError(t, err)
	require.False(t, ok)
}

func TestMatchPatternDoubleStar(t *testing.T) {
	ok, err := MatchPattern("**/nginx:latest", "docker.io/library/nginx:latest")
	require.NoError(t, err)
	require.True(t, ok)

	ok, err = MatchPattern("**/nginx:latest", "docker.io/library/nginx:1.25")
	require.NoError(t, err)
	require.False(t, ok)
}

func TestMatchPatternDigest(t *testing.T) {
	ok, err := MatchPattern("library/nginx@sha256:aaa", "library/nginx@sha256:aaa")
	require.NoError(t, err)
	require.True(t, ok)

	ok, err = MatchPattern("library/nginx@sha256:aaa", "library/nginx@sha256:bbb")
	require.NoError(t, err)
	require.False(t, ok)

	ok, err = MatchPattern("library/nginx@sha256:aaa", "library/nginx:latest")
	require.NoError(t, err)
	require.False(t, ok)
}
