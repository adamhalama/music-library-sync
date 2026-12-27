//go:build !darwin && !linux

package engine

import "context"

func watchStageGrowth(context.Context, string, func(int64)) func() { return func() {} }
