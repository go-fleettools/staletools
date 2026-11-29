//go:build !darwin

package proc

import "context"

// System reports "not measured" on platforms without a process lister.
func System() Lister { return unsupported{} }

type unsupported struct{}

func (unsupported) List(context.Context) (Listing, error) {
	return Listing{}, ErrNotMeasured
}
