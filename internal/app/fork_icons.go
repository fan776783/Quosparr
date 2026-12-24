package app

import (
	_ "embed"
	"github.com/egoist/mygo/ui"
)

//go:embed assets/providers/copilot.svg
var copilotProviderSVG []byte

//go:embed assets/providers/droid.svg
var droidProviderSVG []byte

var (
	copilotProviderIcon = ui.MustParseSVG(copilotProviderSVG)
	droidProviderIcon   = ui.MustParseSVG(droidProviderSVG)
)
