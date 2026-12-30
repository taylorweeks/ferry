//go:build !windows

package main

import (
	"context"
	"errors"
)

// Tests replace these.
var (
	browseTVs = func(ctx context.Context, found func(TV)) error { <-ctx.Done(); return nil }
	sendToTV  = func(context.Context, tvOptions, func(string) (string, error), func(string), func(bool)) (string, error) {
		return "setup", errors.New("AirPlay needs Windows")
	}
)
