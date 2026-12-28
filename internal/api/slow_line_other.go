//go:build !linux

package api

import "context"

func limitSlowLineQueue(context.Context) func() { return func() {} }
