package main

import (
	"context"
	"fmt"
	"strings"
	"syscall"

	"bsl-sync-client/internal/syncclient"
	"github.com/lxn/walk"
	d "github.com/lxn/walk/declarative"
	"github.com/lxn/win"
)

var (
	versionLinkGrayColor   = walk.RGB(130, 136, 145)
	versionLinkUpdateColor = walk.RGB(198, 40, 40)
)

type versionLinkWidget struct {
	widget          *walk.CustomWidget
	currentVersion  string
	latestVersion   string
	updateAvailable bool
	pressed         bool
	onOpen          func(string)

	cachedDPI     int
	normalFont    *walk.Font
	underlineFont *walk.Font
}

func newVersionLinkWidget(currentVersion string, onOpen func(string)) *versionLinkWidget {
	return &versionLinkWidget{
		currentVersion: strings.TrimSpace(currentVersion),
		onOpen:         onOpen,
	}
}

func versionLinkText(currentVersion string, updateAvailable bool) string {
	ver := strings.TrimSpace(currentVersion)
	if ver == "" {
		return "BSLSuite"
	}
	base := "v" + ver
	if updateAvailable {
		return base + " (доступно обновление)"
	}
	return base
}

func versionLinkTooltip(currentVersion, latestVersion string, updateAvailable bool) string {
	cur := strings.TrimSpace(currentVersion)
	lat := strings.TrimSpace(latestVersion)
	if updateAvailable && cur != "" && lat != "" {
		return fmt.Sprintf("Доступно обновление BSLSuite: v%s → v%s — открыть страницу релизов на GitHub", cur, lat)
	}
	if updateAvailable && cur != "" {
		return fmt.Sprintf("Доступно обновление BSLSuite (текущая v%s) — открыть страницу релизов на GitHub", cur)
	}
	if cur != "" {
		return fmt.Sprintf("BSLSuite v%s — открыть страницу релизов на GitHub", cur)
	}
	return "BSLSuite — открыть страницу релизов на GitHub"
}

func (v *versionLinkWidget) Dispose() {
	if v == nil {
		return
	}
	v.clearFonts()
}

func (v *versionLinkWidget) clearFonts() {
	if v.normalFont != nil {
		v.normalFont.Dispose()
		v.normalFont = nil
	}
	if v.underlineFont != nil {
		v.underlineFont.Dispose()
		v.underlineFont = nil
	}
	v.cachedDPI = 0
}

func (v *versionLinkWidget) ensureFonts(dpi int) {
	if dpi == v.cachedDPI && v.normalFont != nil && v.underlineFont != nil {
		return
	}
	v.clearFonts()
	v.cachedDPI = dpi
	v.normalFont, _ = walk.NewFont("Segoe UI", 9, 0)
	v.underlineFont, _ = walk.NewFont("Segoe UI", 9, walk.FontUnderline)
}

func (v *versionLinkWidget) activeFont() *walk.Font {
	if v.updateAvailable && v.underlineFont != nil {
		return v.underlineFont
	}
	return v.normalFont
}

func (v *versionLinkWidget) SetUpdate(latestVersion string, available bool) {
	if v == nil {
		return
	}
	if !available || strings.TrimSpace(v.currentVersion) == "" {
		latestVersion = ""
		available = false
	}
	if v.latestVersion == latestVersion && v.updateAvailable == available {
		return
	}
	v.latestVersion = latestVersion
	v.updateAvailable = available
	v.syncWidget()
}

func (v *versionLinkWidget) syncWidget() {
	if v == nil || v.widget == nil || v.widget.IsDisposed() {
		return
	}
	dpi := max(96, v.widget.DPI())
	v.ensureFonts(dpi)
	text := versionLinkText(v.currentVersion, v.updateAvailable)
	sz := v.measureTextPixels(dpi, text)
	_ = v.widget.SetMinMaxSizePixels(sz, sz)
	v.widget.SetCursor(walk.CursorHand())
	_ = v.widget.SetToolTipText(versionLinkTooltip(v.currentVersion, v.latestVersion, v.updateAvailable))
	v.widget.RequestLayout()
	_ = v.widget.Invalidate()
}

func measureSegoeUITextPixels(dpi, pointSize int, underline bool, text string) (walk.Size, error) {
	if dpi <= 0 {
		dpi = 96
	}
	hdc := win.GetDC(0)
	if hdc == 0 {
		return walk.Size{}, fmt.Errorf("GetDC failed")
	}
	defer win.ReleaseDC(0, hdc)

	var lf win.LOGFONT
	lf.LfHeight = -win.MulDiv(int32(pointSize), int32(dpi), 72)
	lf.LfWeight = win.FW_NORMAL
	if underline {
		lf.LfUnderline = 1
	}
	lf.LfCharSet = win.DEFAULT_CHARSET
	copy(lf.LfFaceName[:], syscall.StringToUTF16("Segoe UI"))

	hFont := win.CreateFontIndirect(&lf)
	if hFont == 0 {
		return walk.Size{}, fmt.Errorf("CreateFontIndirect failed")
	}
	defer win.DeleteObject(win.HGDIOBJ(hFont))

	old := win.SelectObject(hdc, win.HGDIOBJ(hFont))
	defer win.SelectObject(hdc, old)

	utf16 := syscall.StringToUTF16(text)
	var sz win.SIZE
	if !win.GetTextExtentPoint32(hdc, &utf16[0], int32(len(utf16)-1), &sz) {
		return walk.Size{}, fmt.Errorf("GetTextExtentPoint32 failed")
	}
	sc := func(px int) int { return walk.IntFrom96DPI(px, dpi) }
	return walk.Size{
		Width:  max(int(sz.CX)+sc(6), sc(24)),
		Height: max(int(sz.CY)+sc(2), sc(18)),
	}, nil
}

func (v *versionLinkWidget) measureTextPixels(dpi int, text string) walk.Size {
	sc := func(px int) int { return walk.IntFrom96DPI(px, dpi) }
	fallback := walk.Size{Width: sc(max(48, len([]rune(text))*7)), Height: sc(18)}
	sz, err := measureSegoeUITextPixels(dpi, 9, v.updateAvailable, text)
	if err != nil {
		return fallback
	}
	return sz
}

func (v *versionLinkWidget) widgetDecl() d.Widget {
	return d.CustomWidget{
		AssignTo:            &v.widget,
		PaintMode:           d.PaintBuffered,
		InvalidatesOnResize: true,
		MinSize:             d.Size{Width: 64, Height: 18},
		MaxSize:             d.Size{Width: 64, Height: 18},
		OnMouseDown: func(_, _ int, button walk.MouseButton) {
			if button == walk.LeftButton {
				v.pressed = true
			}
		},
		OnMouseUp: func(x, y int, button walk.MouseButton) {
			if button != walk.LeftButton || !v.pressed {
				return
			}
			v.pressed = false
			if v.widget == nil || v.onOpen == nil {
				return
			}
			bounds := v.widget.ClientBoundsPixels()
			if x >= 0 && y >= 0 && x < bounds.Width && y < bounds.Height {
				v.onOpen(syncclient.SuiteReleasesURL)
			}
		},
		PaintPixels: v.paint,
	}
}

func (v *versionLinkWidget) paint(canvas *walk.Canvas, _ walk.Rectangle) error {
	if v.widget == nil {
		return nil
	}
	bounds := v.widget.ClientBoundsPixels()
	if bounds.Width <= 0 || bounds.Height <= 0 {
		return nil
	}
	dpi := max(96, v.widget.DPI())
	prevDPI := v.cachedDPI
	v.ensureFonts(dpi)

	text := versionLinkText(v.currentVersion, v.updateAvailable)
	font := v.activeFont()
	if prevDPI != 0 && prevDPI != dpi {
		sz := v.measureTextPixels(dpi, text)
		_ = v.widget.SetMinMaxSizePixels(sz, sz)
		v.widget.RequestLayout()
	}

	if bgBrush, err := walk.NewSolidColorBrush(walk.Color(win.GetSysColor(win.COLOR_3DFACE))); err == nil {
		_ = canvas.FillRectanglePixels(bgBrush, bounds)
		bgBrush.Dispose()
	}

	color := versionLinkGrayColor
	if v.updateAvailable {
		color = versionLinkUpdateColor
	}
	if font != nil {
		const textFlags = walk.TextLeft | walk.TextVCenter | walk.TextSingleLine | walk.TextNoPrefix
		_ = canvas.DrawTextPixels(text, font, color, bounds, textFlags)
	}
	return nil
}

func (a *application) checkSuiteUpdateOnStartup() {
	if a.stopUpdateCheck != nil {
		a.stopUpdateCheck()
		a.stopUpdateCheck = nil
	}
	if !a.config.CheckUpdatesOnStartup() {
		a.versionLink.SetUpdate("", false)
		return
	}
	if a.versionLink == nil || strings.TrimSpace(a.versionLink.currentVersion) == "" {
		return
	}
	current := a.versionLink.currentVersion
	ctx, cancel := context.WithCancel(a.ctx)
	a.stopUpdateCheck = cancel
	a.operations.Go(func() {
		defer cancel()
		latest, available, err := syncclient.CheckSuiteUpdate(ctx, current)
		if err != nil || ctx.Err() != nil || !available {
			return
		}
		a.runOnUI(func() {
			if ctx.Err() == nil && a.config.CheckUpdatesOnStartup() {
				a.versionLink.SetUpdate(latest, true)
			}
		})
	})
}
