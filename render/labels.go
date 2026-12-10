package render

import (
	"math"
	"strconv"
	"strings"

	"github.com/Jonathan-Improving/githubslashboard/model"
)

// The coloured dots a label's GitHub colour is rendered as. Markdown carries no
// colour of its own, so the nearest dot stands in for the label's swatch.
const (
	dotRed    = "🔴"
	dotOrange = "🟠"
	dotYellow = "🟡"
	dotGreen  = "🟢"
	dotBlue   = "🔵"
	dotPurple = "🟣"
	dotBrown  = "🟤"
	dotBlack  = "⚫"
	dotWhite  = "⚪"
)

// Bounds of the colour-to-dot mapping, in HSL. Lightness and saturation are
// fractions; hue is in degrees.
const (
	labelGreyMaxSat     = 0.18 // below this a colour reads as grey, not a hue
	labelGreyLightSplit = 0.5  // a grey at or above this is white, else black
	labelBlackMaxLight  = 0.15 // darker than this is black whatever its hue
	labelWhiteMinLight  = 0.92 // paler than this is white whatever its hue
	labelBrownMaxLight  = 0.38 // an orange or yellow darker than this is brown
)

// labelHueDots partitions the hue wheel: a hue below upTo (and at or above the
// previous entry's) takes the entry's dot. Pinks and magentas fall to purple,
// the nearer dot, and the wheel's top wraps back to red.
var labelHueDots = []struct {
	upTo float64
	dot  string
}{
	{15, dotRed},
	{45, dotOrange},
	{70, dotYellow},
	{165, dotGreen},
	{255, dotBlue},
	{340, dotPurple},
	{360, dotRed},
}

// labelDot maps a GitHub label colour (six hex digits, '#' optional) to the
// nearest coloured dot. A colour that cannot be parsed renders as white, the
// neutral dot, rather than failing the render.
func labelDot(hex string) string {
	hex = strings.TrimPrefix(strings.TrimSpace(hex), "#")
	if len(hex) != 6 {
		return dotWhite
	}
	v, err := strconv.ParseUint(hex, 16, 32)
	if err != nil {
		return dotWhite
	}
	r := float64(v>>16&0xff) / 255
	g := float64(v>>8&0xff) / 255
	b := float64(v&0xff) / 255

	hi, lo := math.Max(r, math.Max(g, b)), math.Min(r, math.Min(g, b))
	light := (hi + lo) / 2
	switch {
	case light < labelBlackMaxLight:
		return dotBlack
	case light > labelWhiteMinLight:
		return dotWhite
	}
	sat := (hi - lo) / (1 - math.Abs(2*light-1))
	if sat < labelGreyMaxSat {
		if light >= labelGreyLightSplit {
			return dotWhite
		}
		return dotBlack
	}

	var hue float64
	switch d := hi - lo; hi {
	case r:
		hue = math.Mod((g-b)/d, 6)
	case g:
		hue = (b-r)/d + 2
	default:
		hue = (r-g)/d + 4
	}
	hue *= 60
	if hue < 0 {
		hue += 360
	}

	for _, h := range labelHueDots {
		if hue < h.upTo {
			if (h.dot == dotOrange || h.dot == dotYellow) && light < labelBrownMaxLight {
				return dotBrown
			}
			return h.dot
		}
	}
	return dotRed
}

// labelsCell renders an issue's labels for its table row: each label as its
// colour's dot and its name in italics, in GitHub's order, separated by
// spaces. An issue with no labels renders a dash.
func labelsCell(labels []model.IssueLabel) string {
	if len(labels) == 0 {
		return "—"
	}
	parts := make([]string, 0, len(labels))
	for _, l := range labels {
		parts = append(parts, labelDot(l.Color)+" *"+labelName(l.Name)+"*")
	}
	return strings.Join(parts, " ")
}

// labelName flattens a label's name to one table-safe line and escapes the
// Markdown that would end its italics early or break the row.
func labelName(name string) string {
	name = strings.Join(strings.Fields(name), " ")
	name = strings.NewReplacer(`\`, `\\`, "*", `\*`, "_", `\_`).Replace(name)
	return escapePipes(name)
}
