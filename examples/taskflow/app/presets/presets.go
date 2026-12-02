// Package presets defines the image presets of TaskFlow. The app gives
// them to images.WithPresets and the compiler gives them to <f:img>, so a
// preset name means the same sizes at build time and at run time.
package presets

import "github.com/fletchhq/fletch/images"

// All lists every preset.
var All = []images.Preset{
	{
		Name:    "avatar",
		Widths:  []int{32, 64},
		Aspect:  images.Ratio(1, 1),
		Fit:     images.Cover,
		Formats: []images.Format{images.PNG},
	},
	{
		Name:        "card",
		Widths:      []int{64, 128},
		Aspect:      images.Ratio(4, 3),
		Fit:         images.Cover,
		Formats:     []images.Format{images.JPEG},
		Placeholder: images.Blur,
	},
	{
		Name:        "hero",
		Widths:      []int{64, 128},
		Fit:         images.Within,
		Formats:     []images.Format{images.PNG},
		Placeholder: images.Blur,
	},
}
