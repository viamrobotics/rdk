// Package main runs the ctxlog linter. Pass -fix to rewrite the calls it reports.
package main

import (
	"golang.org/x/tools/go/analysis/singlechecker"

	"go.viam.com/rdk/logging/ctxlog"
)

func main() {
	singlechecker.Main(ctxlog.Analyzer)
}
