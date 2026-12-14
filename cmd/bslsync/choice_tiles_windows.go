package main

import (
	"image"
	"image/color"
	"math"
	"strings"

	"github.com/lxn/walk"
	d "github.com/lxn/walk/declarative"
	"github.com/lxn/win"
)

type tileIconKind int

const (
	tileIconXML tileIconKind = iota
	tileIconEDT
	tileIconLocal
	tileIconServer
	tileIconDisk
)

type choiceTileOption struct {
	ID       string
	Title    string
	Subtitle string
	Tooltip  string
	Icon     tileIconKind
	Enabled  bool
}

type tileIconCacheKey struct {
	kind     tileIconKind
	size     int
	selected bool
	enabled  bool
}

type tileCheckCacheKey struct {
	size    int
	checked bool
}

type choiceTileGroup struct {
	options  []choiceTileOption
	selected string
	hovered  int
	widget   *walk.CustomWidget
	onChange func(id string)

	cachedDPI   int
	titleFont   *walk.Font
	boldFont    *walk.Font
	subFont     *walk.Font
	iconBitmaps map[tileIconCacheKey]*walk.Bitmap
	checkBmps   map[tileCheckCacheKey]*walk.Bitmap
}

func newChoiceTileGroup(options []choiceTileOption, initialID string, onChange func(id string)) *choiceTileGroup {
	g := &choiceTileGroup{
		options:     options,
		selected:    initialID,
		hovered:     -1,
		onChange:    onChange,
		iconBitmaps: make(map[tileIconCacheKey]*walk.Bitmap),
		checkBmps:   make(map[tileCheckCacheKey]*walk.Bitmap),
	}
	if !g.isEnabled(g.selected) {
		g.selected = ""
		for _, opt := range options {
			if opt.Enabled {
				g.selected = opt.ID
				break
			}
		}
	}
	return g
}

func (g *choiceTileGroup) Selected() string {
	return g.selected
}

func (g *choiceTileGroup) isEnabled(id string) bool {
	if id == "" {
		return false
	}
	for _, opt := range g.options {
		if opt.ID == id {
			return opt.Enabled
		}
	}
	return false
}

func (g *choiceTileGroup) SetSelected(id string) {
	if !g.isEnabled(id) || g.selected == id {
		return
	}
	g.selected = id
	if g.widget != nil {
		_ = g.widget.Invalidate()
	}
	if g.onChange != nil {
		g.onChange(id)
	}
}

func (g *choiceTileGroup) moveSelection(delta int) {
	if len(g.options) == 0 {
		return
	}
	cur := -1
	for i, opt := range g.options {
		if opt.ID == g.selected {
			cur = i
			break
		}
	}
	for step := 1; step <= len(g.options); step++ {
		next := (cur + delta*step + len(g.options)*len(g.options)) % len(g.options)
		if g.options[next].Enabled {
			g.SetSelected(g.options[next].ID)
			return
		}
	}
}

func (g *choiceTileGroup) Dispose() {
	g.clearResources()
}

func (g *choiceTileGroup) clearResources() {
	if g.titleFont != nil {
		g.titleFont.Dispose()
		g.titleFont = nil
	}
	if g.boldFont != nil {
		g.boldFont.Dispose()
		g.boldFont = nil
	}
	if g.subFont != nil {
		g.subFont.Dispose()
		g.subFont = nil
	}
	for k, bmp := range g.iconBitmaps {
		if bmp != nil {
			bmp.Dispose()
		}
		delete(g.iconBitmaps, k)
	}
	for k, bmp := range g.checkBmps {
		if bmp != nil {
			bmp.Dispose()
		}
		delete(g.checkBmps, k)
	}
	g.cachedDPI = 0
}

func (g *choiceTileGroup) ensureFonts(dpi int) {
	if g.cachedDPI == dpi && g.titleFont != nil && g.boldFont != nil && g.subFont != nil {
		return
	}
	g.clearResources()
	g.cachedDPI = dpi
	g.titleFont, _ = walk.NewFont("Segoe UI", 9, 0)
	g.boldFont, _ = walk.NewFont("Segoe UI", 9, walk.FontBold)
	g.subFont, _ = walk.NewFont("Segoe UI", 8, 0)
}

func (g *choiceTileGroup) iconBitmap(kind tileIconKind, size, dpi int, selected, enabled bool) *walk.Bitmap {
	key := tileIconCacheKey{kind: kind, size: size, selected: selected, enabled: enabled}
	if bmp, ok := g.iconBitmaps[key]; ok {
		return bmp
	}
	img := renderTileIconImage(kind, size, selected, enabled)
	bmp, err := walk.NewBitmapFromImageForDPI(img, dpi)
	if err != nil {
		return nil
	}
	g.iconBitmaps[key] = bmp
	return bmp
}

func (g *choiceTileGroup) checkBitmap(size, dpi int, checked bool) *walk.Bitmap {
	key := tileCheckCacheKey{size: size, checked: checked}
	if bmp, ok := g.checkBmps[key]; ok {
		return bmp
	}
	img := renderCheckBadgeImage(size, checked)
	bmp, err := walk.NewBitmapFromImageForDPI(img, dpi)
	if err != nil {
		return nil
	}
	g.checkBmps[key] = bmp
	return bmp
}

func tileRects(width, height, count, gap int) []walk.Rectangle {
	if count <= 0 || width <= 0 || height <= 0 {
		return nil
	}
	totalGap := gap * (count - 1)
	avail := max(count, width-totalGap)
	baseW := avail / count
	rem := avail % count
	rects := make([]walk.Rectangle, count)
	x := 0
	for i := range count {
		w := baseW
		if i < rem {
			w++
		}
		rects[i] = walk.Rectangle{X: x, Y: 0, Width: w, Height: height}
		x += w + gap
	}
	return rects
}

func tileIndexAt(rects []walk.Rectangle, x, y int) int {
	for i, r := range rects {
		if x >= r.X && x < r.X+r.Width && y >= r.Y && y < r.Y+r.Height {
			return i
		}
	}
	return -1
}

func (g *choiceTileGroup) widgetDecl() d.Widget {
	return d.CustomWidget{
		AssignTo:            &g.widget,
		PaintMode:           d.PaintBuffered,
		InvalidatesOnResize: true,
		Style:               win.WS_TABSTOP,
		MinSize:             d.Size{Height: 56},
		MaxSize:             d.Size{Height: 56},
		OnMouseDown: func(x, y int, button walk.MouseButton) {
			if button != walk.LeftButton || g.widget == nil {
				return
			}
			bounds := g.widget.ClientBoundsPixels()
			dpi := max(96, g.widget.DPI())
			rects := tileRects(bounds.Width, bounds.Height, len(g.options), walk.IntFrom96DPI(8, dpi))
			idx := tileIndexAt(rects, x, y)
			if idx >= 0 && g.options[idx].Enabled {
				_ = g.widget.SetFocus()
				g.SetSelected(g.options[idx].ID)
			}
		},
		OnMouseMove: func(x, y int, _ walk.MouseButton) {
			if g.widget == nil {
				return
			}
			bounds := g.widget.ClientBoundsPixels()
			dpi := max(96, g.widget.DPI())
			rects := tileRects(bounds.Width, bounds.Height, len(g.options), walk.IntFrom96DPI(8, dpi))
			idx := tileIndexAt(rects, x, y)
			if idx != g.hovered {
				g.hovered = idx
				if idx >= 0 && g.options[idx].Enabled {
					g.widget.SetCursor(walk.CursorHand())
				} else {
					g.widget.SetCursor(walk.CursorArrow())
				}
				if idx >= 0 {
					_ = g.widget.SetToolTipText(g.options[idx].Tooltip)
				} else {
					_ = g.widget.SetToolTipText("")
				}
				_ = g.widget.Invalidate()
			}
		},
		OnKeyDown: func(key walk.Key) {
			switch key {
			case walk.KeyLeft, walk.KeyUp:
				g.moveSelection(-1)
			case walk.KeyRight, walk.KeyDown:
				g.moveSelection(1)
			}
		},
		PaintPixels: g.paint,
	}
}

func (g *choiceTileGroup) paint(canvas *walk.Canvas, _ walk.Rectangle) error {
	if g.widget == nil {
		return nil
	}
	bounds := g.widget.ClientBoundsPixels()
	if bounds.Width <= 0 || bounds.Height <= 0 {
		return nil
	}
	dpi := max(96, g.widget.DPI())
	sc := func(v int) int { return walk.IntFrom96DPI(v, dpi) }
	g.ensureFonts(dpi)

	bgBrush, err := walk.NewSolidColorBrush(walk.Color(win.GetSysColor(win.COLOR_3DFACE)))
	if err == nil {
		_ = canvas.FillRectanglePixels(bgBrush, bounds)
		bgBrush.Dispose()
	}

	gap := sc(8)
	rects := tileRects(bounds.Width, bounds.Height, len(g.options), gap)
	corner := walk.Size{Width: sc(12), Height: sc(12)}
	iconSize := sc(32)
	badgeSize := sc(15)

	for i, opt := range g.options {
		r := rects[i]
		selected := opt.Enabled && opt.ID == g.selected
		hovered := opt.Enabled && i == g.hovered && !selected

		var fillColor, borderColor, titleColor, subColor walk.Color
		switch {
		case !opt.Enabled:
			fillColor = walk.RGB(244, 245, 247)
			borderColor = walk.RGB(220, 224, 230)
			titleColor = walk.RGB(145, 151, 160)
			subColor = walk.RGB(162, 168, 176)
		case selected:
			fillColor = walk.RGB(234, 244, 255)
			borderColor = walk.RGB(0, 103, 192)
			titleColor = walk.RGB(12, 52, 98)
			subColor = walk.RGB(62, 96, 134)
		case hovered:
			fillColor = walk.RGB(248, 251, 255)
			borderColor = walk.RGB(112, 160, 212)
			titleColor = walk.RGB(28, 32, 38)
			subColor = walk.RGB(94, 102, 114)
		default:
			fillColor = walk.RGB(255, 255, 255)
			borderColor = walk.RGB(204, 210, 218)
			titleColor = walk.RGB(28, 32, 38)
			subColor = walk.RGB(104, 112, 124)
		}

		cardRect := walk.Rectangle{X: r.X, Y: r.Y, Width: max(1, r.Width-1), Height: max(1, r.Height-1)}
		if brush, bErr := walk.NewSolidColorBrush(fillColor); bErr == nil {
			_ = canvas.FillRoundedRectanglePixels(brush, cardRect, corner)
			brush.Dispose()
		}
		if pen, pErr := walk.NewCosmeticPen(walk.PenSolid, borderColor); pErr == nil {
			_ = canvas.DrawRoundedRectanglePixels(pen, cardRect, corner)
			if selected {
				inner := walk.Rectangle{
					X:      cardRect.X + 1,
					Y:      cardRect.Y + 1,
					Width:  max(1, cardRect.Width-2),
					Height: max(1, cardRect.Height-2),
				}
				innerCorner := walk.Size{Width: max(2, corner.Width-2), Height: max(2, corner.Height-2)}
				_ = canvas.DrawRoundedRectanglePixels(pen, inner, innerCorner)
			}
			pen.Dispose()
		}

		// Left icon badge.
		iconX := r.X + sc(10)
		iconY := r.Y + (r.Height-iconSize)/2
		if bmp := g.iconBitmap(opt.Icon, iconSize, dpi, selected, opt.Enabled); bmp != nil {
			_ = canvas.DrawBitmapWithOpacityPixels(bmp, walk.Rectangle{X: iconX, Y: iconY, Width: iconSize, Height: iconSize}, 255)
		}

		// Top-right selection indicator.
		if opt.Enabled {
			bx := r.X + r.Width - badgeSize - sc(8)
			by := r.Y + sc(8)
			if bmp := g.checkBitmap(badgeSize, dpi, selected); bmp != nil {
				_ = canvas.DrawBitmapWithOpacityPixels(bmp, walk.Rectangle{X: bx, Y: by, Width: badgeSize, Height: badgeSize}, 255)
			}
		}

		// Title and subtitle text.
		textX := iconX + iconSize + sc(9)
		titleRightPad := sc(10)
		if opt.Enabled {
			titleRightPad = badgeSize + sc(14)
		}
		titleW := max(1, r.X+r.Width-textX-titleRightPad)
		subW := max(1, r.X+r.Width-textX-sc(10))

		topY := r.Y + sc(9)
		titleH := sc(19)
		subY := topY + titleH
		subH := max(1, r.Height-subY-sc(7))

		tFont := g.titleFont
		if selected && g.boldFont != nil {
			tFont = g.boldFont
		}
		const textFlags = walk.TextLeft | walk.TextVCenter | walk.TextSingleLine | walk.TextEndEllipsis | walk.TextNoPrefix
		if tFont != nil {
			_ = canvas.DrawTextPixels(opt.Title, tFont, titleColor, walk.Rectangle{X: textX, Y: topY, Width: titleW, Height: titleH}, textFlags)
		}
		if g.subFont != nil && opt.Subtitle != "" {
			_ = canvas.DrawTextPixels(opt.Subtitle, g.subFont, subColor, walk.Rectangle{X: textX, Y: subY, Width: subW, Height: subH}, textFlags)
		}
	}

	return nil
}

// --- Supersampled vector icon rendering (crisp at any Windows DPI) ---

type tilePalette struct {
	badgeBG color.NRGBA
	primary color.NRGBA
	accent  color.NRGBA
}

func paletteForTileIcon(kind tileIconKind, selected, enabled bool) tilePalette {
	if !enabled {
		return tilePalette{
			badgeBG: color.NRGBA{232, 235, 240, 255},
			primary: color.NRGBA{156, 163, 175, 255},
			accent:  color.NRGBA{176, 182, 192, 255},
		}
	}
	switch kind {
	case tileIconXML:
		bg := color.NRGBA{255, 241, 222, 255}
		if selected {
			bg = color.NRGBA{254, 232, 200, 255}
		}
		return tilePalette{
			badgeBG: bg,
			primary: color.NRGBA{214, 108, 12, 255},
			accent:  color.NRGBA{242, 154, 46, 255},
		}
	case tileIconEDT:
		bg := color.NRGBA{234, 236, 255, 255}
		if selected {
			bg = color.NRGBA{220, 225, 255, 255}
		}
		return tilePalette{
			badgeBG: bg,
			primary: color.NRGBA{67, 56, 202, 255},
			accent:  color.NRGBA{234, 179, 8, 255},
		}
	case tileIconLocal:
		bg := color.NRGBA{228, 247, 239, 255}
		if selected {
			bg = color.NRGBA{209, 243, 229, 255}
		}
		return tilePalette{
			badgeBG: bg,
			primary: color.NRGBA{13, 142, 104, 255},
			accent:  color.NRGBA{32, 178, 134, 255},
		}
	case tileIconServer:
		bg := color.NRGBA{228, 241, 255, 255}
		if selected {
			bg = color.NRGBA{206, 231, 255, 255}
		}
		return tilePalette{
			badgeBG: bg,
			primary: color.NRGBA{2, 112, 209, 255},
			accent:  color.NRGBA{56, 152, 236, 255},
		}
	default: // tileIconDisk
		bg := color.NRGBA{236, 240, 245, 255}
		if selected {
			bg = color.NRGBA{222, 229, 238, 255}
		}
		return tilePalette{
			badgeBG: bg,
			primary: color.NRGBA{92, 106, 126, 255},
			accent:  color.NRGBA{134, 148, 168, 255},
		}
	}
}

func distToSegment(px, py, ax, ay, bx, by float64) float64 {
	dx, dy := bx-ax, by-ay
	l2 := dx*dx + dy*dy
	if l2 == 0 {
		return math.Hypot(px-ax, py-ay)
	}
	t := ((px-ax)*dx + (py-ay)*dy) / l2
	if t < 0 {
		t = 0
	} else if t > 1 {
		t = 1
	}
	return math.Hypot(px-(ax+t*dx), py-(ay+t*dy))
}

func inRoundedRect(x, y, cx, cy, hw, hh, r float64) bool {
	qx := math.Abs(x-cx) - (hw - r)
	qy := math.Abs(y-cy) - (hh - r)
	if qx <= 0 && qy <= 0 {
		return true
	}
	ox := math.Max(qx, 0)
	oy := math.Max(qy, 0)
	return ox*ox+oy*oy <= r*r
}

func blendOver(dst, src color.NRGBA) color.NRGBA {
	if src.A == 0 {
		return dst
	}
	if src.A == 255 || dst.A == 0 {
		return src
	}
	sa := float64(src.A) / 255.0
	da := float64(dst.A) / 255.0
	outA := sa + da*(1-sa)
	if outA <= 0 {
		return color.NRGBA{}
	}
	r := (float64(src.R)*sa + float64(dst.R)*da*(1-sa)) / outA
	g := (float64(src.G)*sa + float64(dst.G)*da*(1-sa)) / outA
	b := (float64(src.B)*sa + float64(dst.B)*da*(1-sa)) / outA
	return color.NRGBA{
		R: uint8(math.Round(r)),
		G: uint8(math.Round(g)),
		B: uint8(math.Round(b)),
		A: uint8(math.Round(outA * 255.0)),
	}
}

func sampleTileIcon(kind tileIconKind, u, v float64, pal tilePalette) color.NRGBA {
	// Normalized coordinates u, v in [0, 1].
	if !inRoundedRect(u, v, 0.5, 0.5, 0.47, 0.47, 0.22) {
		return color.NRGBA{}
	}
	c := pal.badgeBG

	switch kind {
	case tileIconXML:
		// Crisp </> code glyph.
		stroke := 0.044
		dLeft := math.Min(
			distToSegment(u, v, 0.34, 0.33, 0.20, 0.50),
			distToSegment(u, v, 0.20, 0.50, 0.34, 0.67),
		)
		dRight := math.Min(
			distToSegment(u, v, 0.66, 0.33, 0.80, 0.50),
			distToSegment(u, v, 0.80, 0.50, 0.66, 0.67),
		)
		dSlash := distToSegment(u, v, 0.55, 0.29, 0.45, 0.71)
		if dLeft <= stroke || dRight <= stroke {
			c = pal.primary
		} else if dSlash <= stroke*0.95 {
			c = pal.accent
		}

	case tileIconEDT:
		// Isometric diamond/cube emblem with 1C gold top facet and indigo side facets.
		dx := u - 0.5
		dy := v - 0.5
		// Top facet (gold): diamond centered around (0.5, 0.36)
		inTop := math.Abs(dx)/0.28+math.Abs(v-0.36)/0.14 <= 1.0
		// Left lower facet (primary indigo)
		inLeft := dx >= -0.28 && dx <= -0.015 &&
			v >= 0.36+0.5*(dx+0.28)+0.01 &&
			v <= 0.62+0.5*(dx+0.28)
		// Right lower facet (deeper indigo)
		inRight := dx >= 0.015 && dx <= 0.28 &&
			v >= 0.36+0.5*(0.28-dx)+0.01 &&
			v <= 0.62+0.5*(0.28-dx)
		_ = dy
		switch {
		case inTop:
			c = pal.accent
		case inLeft:
			c = pal.primary
		case inRight:
			c = color.NRGBA{
				R: uint8(float64(pal.primary.R) * 0.76),
				G: uint8(float64(pal.primary.G) * 0.76),
				B: uint8(float64(pal.primary.B) * 0.88),
				A: 255,
			}
		}

	case tileIconLocal:
		// Desktop monitor silhouette (screen frame + stand + base).
		inOuter := inRoundedRect(u, v, 0.5, 0.43, 0.28, 0.19, 0.06)
		inInner := inRoundedRect(u, v, 0.5, 0.43, 0.21, 0.125, 0.02)
		inNeck := math.Abs(u-0.5) <= 0.045 && v >= 0.61 && v <= 0.71
		inBase := inRoundedRect(u, v, 0.5, 0.73, 0.16, 0.032, 0.025)
		if (inOuter && !inInner) || inNeck || inBase {
			c = pal.primary
		} else if inInner {
			c = blendOver(c, color.NRGBA{pal.accent.R, pal.accent.G, pal.accent.B, 55})
		}

	case tileIconServer:
		// Crisp cloud silhouette (3 overlapping circles + flat bottom bar).
		inCloud := math.Hypot(u-0.34, v-0.55) <= 0.135 ||
			math.Hypot(u-0.51, v-0.44) <= 0.175 ||
			math.Hypot(u-0.67, v-0.56) <= 0.125 ||
			(u >= 0.33 && u <= 0.68 && v >= 0.50 && v <= 0.685)
		if inCloud {
			c = pal.primary
		}

	case tileIconDisk:
		// Folder silhouette (tab + body).
		inTab := inRoundedRect(u, v, 0.35, 0.36, 0.13, 0.06, 0.03)
		inBody := inRoundedRect(u, v, 0.50, 0.54, 0.28, 0.18, 0.05)
		inStripe := u >= 0.24 && u <= 0.76 && v >= 0.43 && v <= 0.465
		if inBody {
			c = pal.primary
			if inStripe {
				c = pal.accent
			}
		} else if inTab {
			c = pal.accent
		}
	}
	return c
}

func renderTileIconImage(kind tileIconKind, size int, selected, enabled bool) *image.RGBA {
	if size < 8 {
		size = 8
	}
	pal := paletteForTileIcon(kind, selected, enabled)
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	const ss = 4
	const inv = 1.0 / float64(ss*ss)
	fSize := float64(size)
	for y := range size {
		for x := range size {
			var rSum, gSum, bSum, aSum float64
			for sy := range ss {
				v := (float64(y) + (float64(sy)+0.5)/ss) / fSize
				for sx := range ss {
					u := (float64(x) + (float64(sx)+0.5)/ss) / fSize
					col := sampleTileIcon(kind, u, v, pal)
					a := float64(col.A) / 255.0
					rSum += float64(col.R) * a
					gSum += float64(col.G) * a
					bSum += float64(col.B) * a
					aSum += a
				}
			}
			aAvg := aSum * inv
			if aAvg <= 0 {
				continue
			}
			img.SetRGBA(x, y, color.RGBA{
				R: uint8(min(255, math.Round(rSum*inv))),
				G: uint8(min(255, math.Round(gSum*inv))),
				B: uint8(min(255, math.Round(bSum*inv))),
				A: uint8(min(255, math.Round(aAvg*255.0))),
			})
		}
	}
	return img
}

func renderCheckBadgeImage(size int, checked bool) *image.RGBA {
	if size < 8 {
		size = 8
	}
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	const ss = 4
	const inv = 1.0 / float64(ss*ss)
	fSize := float64(size)
	accent := color.NRGBA{0, 103, 192, 255}
	ring := color.NRGBA{186, 194, 206, 255}
	white := color.NRGBA{255, 255, 255, 255}
	for y := range size {
		for x := range size {
			var rSum, gSum, bSum, aSum float64
			for sy := range ss {
				v := (float64(y) + (float64(sy)+0.5)/ss) / fSize
				for sx := range ss {
					u := (float64(x) + (float64(sx)+0.5)/ss) / fSize
					dist := math.Hypot(u-0.5, v-0.5)
					var col color.NRGBA
					if checked {
						if dist <= 0.46 {
							col = accent
							dCheck := math.Min(
								distToSegment(u, v, 0.28, 0.52, 0.43, 0.67),
								distToSegment(u, v, 0.43, 0.67, 0.72, 0.35),
							)
							if dCheck <= 0.068 {
								col = white
							}
						}
					} else if dist <= 0.45 && dist >= 0.34 {
						col = ring
					}
					a := float64(col.A) / 255.0
					rSum += float64(col.R) * a
					gSum += float64(col.G) * a
					bSum += float64(col.B) * a
					aSum += a
				}
			}
			aAvg := aSum * inv
			if aAvg <= 0 {
				continue
			}
			img.SetRGBA(x, y, color.RGBA{
				R: uint8(min(255, math.Round(rSum*inv))),
				G: uint8(min(255, math.Round(gSum*inv))),
				B: uint8(min(255, math.Round(bSum*inv))),
				A: uint8(min(255, math.Round(aAvg*255.0))),
			})
		}
	}
	return img
}

func modeTileOptions(modes projectModesChoice, includeDiskOnly bool) []choiceTileOption {
	localSub := "На этом ПК, без копирования"
	if !modes.localAvail {
		localSub = "Недоступен (нет компонентов)"
	}
	remoteSub := "С копированием"
	if !modes.remoteAvail {
		if strings.Contains(modes.remoteLabel, "не указан") {
			remoteSub = "Не настроен"
		} else {
			remoteSub = "Требуется вход OAuth"
		}
	}
	opts := []choiceTileOption{
		{
			ID:       "local",
			Title:    "Локальный MCP",
			Subtitle: localSub,
			Tooltip:  modes.localLabel,
			Icon:     tileIconLocal,
			Enabled:  modes.localAvail,
		},
		{
			ID:       "remote",
			Title:    "Сервер BSL Hub",
			Subtitle: remoteSub,
			Tooltip:  modes.remoteLabel,
			Icon:     tileIconServer,
			Enabled:  modes.remoteAvail,
		},
	}
	if includeDiskOnly {
		opts = append(opts, choiceTileOption{
			ID:       "disk",
			Title:    "Только на диск",
			Subtitle: "Без подключения",
			Tooltip:  "Файлы будут только распакованы в выбранную папку без добавления в список репозиториев.",
			Icon:     tileIconDisk,
			Enabled:  true,
		})
	}
	return opts
}

func defaultModeTileID(modes projectModesChoice, includeDiskOnly bool) string {
	switch {
	case modes.defaultLoc:
		return "local"
	case modes.defaultRem:
		return "remote"
	case includeDiskOnly:
		return "disk"
	default:
		return ""
	}
}

func dataSourceModeTileOptions(modes projectModesChoice, allowLocal, allowRemote bool) []choiceTileOption {
	localEnabled := modes.localAvail || allowLocal
	remoteEnabled := modes.remoteAvail || allowRemote

	localSub := "На этом ПК"
	localTip := "Доступ к базе 1С через локальный MCP-сервер на этом ПК."
	if !modes.localAvail {
		localSub = "Недоступен (нет компонентов)"
		localTip = modes.localLabel
	}

	remoteSub := "На сервере"
	remoteTip := "Доступ к базе 1С через серверный BSL Hub (напрямую с сервера или через релей)."
	if !modes.remoteAvail {
		if strings.Contains(modes.remoteLabel, "не указан") {
			remoteSub = "Не настроен"
		} else {
			remoteSub = "Требуется вход OAuth"
		}
		remoteTip = modes.remoteLabel
	}

	return []choiceTileOption{
		{
			ID:       "local",
			Title:    "Локальный MCP",
			Subtitle: localSub,
			Tooltip:  localTip,
			Icon:     tileIconLocal,
			Enabled:  localEnabled,
		},
		{
			ID:       "remote",
			Title:    "Сервер BSL Hub",
			Subtitle: remoteSub,
			Tooltip:  remoteTip,
			Icon:     tileIconServer,
			Enabled:  remoteEnabled,
		},
	}
}

func defaultDataSourceModeTileID(modes projectModesChoice, initialLocal, initialRemote, isNew bool) string {
	if !isNew {
		switch {
		case initialRemote && !initialLocal:
			return "remote"
		case initialLocal:
			return "local"
		}
	}
	return defaultModeTileID(modes, false)
}
