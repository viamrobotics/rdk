//go:build cgo && !no_cgo

package gostream

import (
	// comment for linter.
	_ "github.com/pion/mediadevices/pkg/driver/microphone"
)
