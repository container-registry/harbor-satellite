package store

import (
	"context"
	"sync/atomic"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
)

// copiedBytes counts descriptor sizes oras reports through PostCopy for one
// attempt. A negative size is unknown and is ignored.
type copiedBytes struct {
	n atomic.Int64
}

type copiedBytesKey struct{}

func withCopiedBytes(ctx context.Context) context.Context {
	return context.WithValue(ctx, copiedBytesKey{}, &copiedBytes{})
}

func noteCopiedBytes(ctx context.Context, size int64) {
	if ctx == nil || size < 0 {
		return
	}
	meter, ok := ctx.Value(copiedBytesKey{}).(*copiedBytes)
	if !ok {
		return
	}
	meter.n.Add(size)
}

func copiedByteCount(ctx context.Context) int64 {
	if ctx == nil {
		return 0
	}
	meter, ok := ctx.Value(copiedBytesKey{}).(*copiedBytes)
	if !ok {
		return 0
	}
	return meter.n.Load()
}

// countingCopyGraphOptions records each copied descriptor on ctx.
// oras calls PostCopy with the context passed to Copy or CopyGraph.
func countingCopyGraphOptions() oras.CopyGraphOptions {
	options := oras.DefaultCopyGraphOptions
	options.PostCopy = func(ctx context.Context, desc ocispec.Descriptor) error {
		noteCopiedBytes(ctx, desc.Size)
		return nil
	}
	return options
}

func countingCopyOptions() oras.CopyOptions {
	options := oras.DefaultCopyOptions
	options.CopyGraphOptions = countingCopyGraphOptions()
	return options
}
