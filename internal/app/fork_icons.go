package app

import (
	_ "embed"
	"github.com/egoist/mygo/ui"
)

//go:embed assets/providers/copilot.svg
var copilotProviderSVG []byte

//go:embed assets/providers/droid.svg
var droidProviderSVG []byte

//go:embed assets/providers/omppass-color.svg
var ompPassProviderSVG []byte

//go:embed assets/providers/omppass.svg
var ompPassMonoProviderSVG []byte

var (
	copilotProviderIcon     = ui.MustParseSVG(copilotProviderSVG)
	droidProviderIcon       = ui.MustParseSVG(droidProviderSVG)
	ompPassProviderIcon     = ui.MustParseSVG(ompPassProviderSVG)
	ompPassMonoProviderIcon = ui.MustParseSVG(ompPassMonoProviderSVG)
)
