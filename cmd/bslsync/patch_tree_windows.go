package main

import (
	"syscall"
	"unsafe"

	"bsl-sync-client/internal/patchdiff"
	"github.com/lxn/walk"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"
)

const (
	tvStateUnchecked     = 1
	tvStateChecked       = 2
	tvStateIndeterminate = 3

	tvmHitTest          = win.TV_FIRST + 17
	tvmSetItemHeight    = win.TV_FIRST + 27
	tvhtOnItemStateIcon = 0x0040
	tvsilNormal         = 0
	tvsilState          = 2
)

type tvHitTestInfo struct {
	Pt    win.POINT
	Flags uint32
	HItem win.HTREEITEM
}

// patchTreeControl wraps a native Win32 SysTreeView32 inside a walk.Composite
// with DPI-aware font, 3-state checkbox image list (unchecked, checked, gray
// partial), and multi-DPI 1C metadata icons.
type patchTreeControl struct {
	host         *walk.Composite
	hwnd         win.HWND
	stateImgList win.HIMAGELIST
	iconImgList  win.HIMAGELIST
	iconIndices  map[string]int32
	prevProc     uintptr
	procCB       uintptr
	root         *patchdiff.TreeNode
	itemToNode   map[win.HTREEITEM]*patchdiff.TreeNode
	nodeToItem   map[*patchdiff.TreeNode]win.HTREEITEM
	onChanged    func()
}

func newPatchTreeControl(host *walk.Composite, fontSource win.HWND, root *patchdiff.TreeNode, onChanged func()) (*patchTreeControl, error) {
	ctrl := &patchTreeControl{
		host:       host,
		root:       root,
		itemToNode: make(map[win.HTREEITEM]*patchdiff.TreeNode),
		nodeToItem: make(map[*patchdiff.TreeNode]win.HTREEITEM),
		onChanged:  onChanged,
	}

	className, _ := windows.UTF16PtrFromString("SysTreeView32")
	style := uint32(win.WS_CHILD | win.WS_VISIBLE | win.WS_TABSTOP |
		win.TVS_HASBUTTONS | win.TVS_HASLINES | win.TVS_LINESATROOT | win.TVS_SHOWSELALWAYS)
	hwnd := win.CreateWindowEx(
		win.WS_EX_CLIENTEDGE,
		className,
		nil,
		style,
		0, 0, 100, 100,
		host.Handle(),
		0,
		win.GetModuleHandle(nil),
		nil,
	)
	if hwnd == 0 {
		return nil, syscall.GetLastError()
	}
	ctrl.hwnd = hwnd

	// Reuse the DPI-scaled Segoe UI font created by walk for sibling dialog controls.
	var hfont uintptr
	if fontSource != 0 {
		hfont = win.SendMessage(fontSource, win.WM_GETFONT, 0, 0)
	}
	if hfont == 0 {
		hfont = win.SendMessage(host.Handle(), win.WM_GETFONT, 0, 0)
	}
	if hfont == 0 {
		hfont = uintptr(win.GetStockObject(win.DEFAULT_GUI_FONT))
	}
	if hfont != 0 {
		win.SendMessage(hwnd, win.WM_SETFONT, hfont, 1)
	}

	dpi := host.DPI()
	if dpi <= 0 {
		dpi = 96
	}
	_, iconSize := iconScaleForDPI(dpi)

	if imgList, indices, _ := buildMetadataImageList(dpi, root); imgList != 0 {
		ctrl.iconImgList = imgList
		ctrl.iconIndices = indices
		win.SendMessage(hwnd, win.TVM_SETIMAGELIST, tvsilNormal, uintptr(imgList))
	}

	if stateList := createThreeStateCheckboxImageList(iconSize); stateList != 0 {
		ctrl.stateImgList = stateList
		win.SendMessage(hwnd, win.TVM_SETIMAGELIST, tvsilState, uintptr(stateList))
	}

	itemHeight := iconSize + max(4, iconSize/4)
	win.SendMessage(hwnd, tvmSetItemHeight, uintptr(itemHeight), 0)

	ctrl.procCB = syscall.NewCallback(ctrl.wndProc)
	ctrl.prevProc = win.SetWindowLongPtr(hwnd, win.GWLP_WNDPROC, ctrl.procCB)

	ctrl.populate(root, win.TVI_ROOT)
	ctrl.expandAll(root)
	ctrl.resize()

	host.SizeChanged().Attach(func() {
		ctrl.resize()
	})
	host.Disposing().Attach(func() {
		ctrl.dispose()
	})
	return ctrl, nil
}

func (c *patchTreeControl) resize() {
	if c.hwnd == 0 || c.host == nil {
		return
	}
	b := c.host.ClientBoundsPixels()
	win.MoveWindow(c.hwnd, int32(b.X), int32(b.Y), int32(b.Width), int32(b.Height), true)
}

func (c *patchTreeControl) dispose() {
	if c.hwnd != 0 && c.prevProc != 0 {
		win.SetWindowLongPtr(c.hwnd, win.GWLP_WNDPROC, c.prevProc)
		c.prevProc = 0
	}
	if c.hwnd != 0 {
		win.DestroyWindow(c.hwnd)
		c.hwnd = 0
	}
	if c.stateImgList != 0 {
		win.ImageList_Destroy(c.stateImgList)
		c.stateImgList = 0
	}
	if c.iconImgList != 0 {
		win.ImageList_Destroy(c.iconImgList)
		c.iconImgList = 0
	}
}

func (c *patchTreeControl) iconIndexFor(node *patchdiff.TreeNode) int32 {
	if len(c.iconIndices) == 0 || node == nil {
		return 0
	}
	if idx, ok := c.iconIndices[node.Icon]; ok {
		return idx
	}
	if idx, ok := c.iconIndices["configuration"]; ok {
		return idx
	}
	return 0
}

func (c *patchTreeControl) populate(node *patchdiff.TreeNode, parent win.HTREEITEM) {
	if node == nil {
		return
	}
	textPtr, _ := windows.UTF16PtrFromString(node.DisplayLabel())
	item := win.TVITEM{
		Mask:      win.TVIF_TEXT | win.TVIF_STATE,
		PszText:   uintptr(unsafe.Pointer(textPtr)),
		StateMask: win.TVIS_STATEIMAGEMASK,
		State:     stateImageMask(node.Check),
	}
	if c.iconImgList != 0 {
		imgIdx := c.iconIndexFor(node)
		item.Mask |= win.TVIF_IMAGE | win.TVIF_SELECTEDIMAGE
		item.IImage = imgIdx
		item.ISelectedImage = imgIdx
	}
	ins := win.TVINSERTSTRUCT{
		HParent:      parent,
		HInsertAfter: win.TVI_LAST,
		Item:         item,
	}
	hItem := win.HTREEITEM(win.SendMessage(c.hwnd, win.TVM_INSERTITEM, 0, uintptr(unsafe.Pointer(&ins))))
	if hItem == 0 {
		return
	}
	c.itemToNode[hItem] = node
	c.nodeToItem[node] = hItem
	for _, child := range node.Children {
		c.populate(child, hItem)
	}
}

func (c *patchTreeControl) expandAll(node *patchdiff.TreeNode) {
	if node == nil || len(node.Children) == 0 {
		return
	}
	if hItem, ok := c.nodeToItem[node]; ok {
		win.SendMessage(c.hwnd, win.TVM_EXPAND, win.TVE_EXPAND, uintptr(hItem))
	}
	for _, child := range node.Children {
		c.expandAll(child)
	}
}

func (c *patchTreeControl) syncStates() {
	for node, hItem := range c.nodeToItem {
		item := win.TVITEM{
			Mask:      win.TVIF_HANDLE | win.TVIF_STATE,
			HItem:     hItem,
			StateMask: win.TVIS_STATEIMAGEMASK,
			State:     stateImageMask(node.Check),
		}
		win.SendMessage(c.hwnd, win.TVM_SETITEM, 0, uintptr(unsafe.Pointer(&item)))
	}
	win.InvalidateRect(c.hwnd, nil, false)
}

func (c *patchTreeControl) SetAllChecked(checked bool) {
	if c.root == nil {
		return
	}
	c.root.SetChecked(checked)
	c.syncStates()
	if c.onChanged != nil {
		c.onChanged()
	}
}

func (c *patchTreeControl) toggleItem(hItem win.HTREEITEM) {
	node, ok := c.itemToNode[hItem]
	if !ok {
		return
	}
	node.Toggle()
	c.syncStates()
	if c.onChanged != nil {
		c.onChanged()
	}
}

func (c *patchTreeControl) wndProc(hwnd win.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case win.WM_LBUTTONDOWN, win.WM_LBUTTONDBLCLK:
		hti := tvHitTestInfo{
			Pt: win.POINT{
				X: int32(win.GET_X_LPARAM(lParam)),
				Y: int32(win.GET_Y_LPARAM(lParam)),
			},
		}
		win.SendMessage(hwnd, tvmHitTest, 0, uintptr(unsafe.Pointer(&hti)))
		if hti.HItem != 0 && (hti.Flags&tvhtOnItemStateIcon) != 0 {
			win.SetFocus(hwnd)
			c.toggleItem(hti.HItem)
			return 0
		}
	case win.WM_KEYDOWN:
		if wParam == win.VK_SPACE {
			hItem := win.HTREEITEM(win.SendMessage(hwnd, win.TVM_GETNEXTITEM, win.TVGN_CARET, 0))
			if hItem != 0 {
				c.toggleItem(hItem)
			}
			return 0
		}
	}
	return win.CallWindowProc(c.prevProc, hwnd, msg, wParam, lParam)
}

func stateImageMask(state patchdiff.CheckState) uint32 {
	switch state {
	case patchdiff.CheckChecked:
		return tvStateChecked << 12
	case patchdiff.CheckIndeterminate:
		return tvStateIndeterminate << 12
	default:
		return tvStateUnchecked << 12
	}
}

// createThreeStateCheckboxImageList creates a DPI-scaled Win32 HIMAGELIST containing:
//
//	0: empty placeholder (TVSIL_STATE uses 1-based indices)
//	1: unchecked box
//	2: checked box (blue with white checkmark)
//	3: indeterminate / partial box (gray border with gray inner square)
func createThreeStateCheckboxImageList(size int) win.HIMAGELIST {
	if size < 16 {
		size = 16
	}
	const count = 4
	imgList := win.ImageList_Create(int32(size), int32(size), win.ILC_COLOR32, count, 0)
	if imgList == 0 {
		return 0
	}

	width := size * count
	bi := win.BITMAPINFO{
		BmiHeader: win.BITMAPINFOHEADER{
			BiSize:        uint32(unsafe.Sizeof(win.BITMAPINFOHEADER{})),
			BiWidth:       int32(width),
			BiHeight:      -int32(size), // top-down DIB
			BiPlanes:      1,
			BiBitCount:    32,
			BiCompression: win.BI_RGB,
		},
	}

	hdc := win.GetDC(0)
	var bits unsafe.Pointer
	hbmp := win.CreateDIBSection(hdc, &bi.BmiHeader, win.DIB_RGB_COLORS, &bits, 0, 0)
	win.ReleaseDC(0, hdc)
	if hbmp == 0 || bits == nil {
		win.ImageList_Destroy(imgList)
		return 0
	}

	pixels := unsafe.Slice((*uint32)(bits), width*size)
	setPx := func(slot, x, y int, bgra uint32) {
		if x < 0 || x >= size || y < 0 || y >= size {
			return
		}
		pixels[y*width+slot*size+x] = bgra
	}
	fillRect := func(slot, x0, y0, x1, y1 int, bgra uint32) {
		for y := y0; y <= y1; y++ {
			for x := x0; x <= x1; x++ {
				setPx(slot, x, y, bgra)
			}
		}
	}
	drawBorder := func(slot, x0, y0, x1, y1, thickness int, bgra uint32) {
		for t := 0; t < thickness; t++ {
			for x := x0; x <= x1; x++ {
				setPx(slot, x, y0+t, bgra)
				setPx(slot, x, y1-t, bgra)
			}
			for y := y0; y <= y1; y++ {
				setPx(slot, x0+t, y, bgra)
				setPx(slot, x1-t, y, bgra)
			}
		}
	}
	drawThickLine := func(slot, x0, y0, x1, y1, radius int, bgra uint32) {
		dx := x1 - x0
		dy := y1 - y0
		steps := max(absInt(dx), absInt(dy))
		if steps == 0 {
			fillRect(slot, x0-radius, y0-radius, x0+radius, y0+radius, bgra)
			return
		}
		for i := 0; i <= steps; i++ {
			x := x0 + dx*i/steps
			y := y0 + dy*i/steps
			fillRect(slot, x-radius, y-radius, x+radius, y+radius, bgra)
		}
	}

	const (
		colWhite      uint32 = 0xFFFFFFFF
		colBorder     uint32 = 0xFF767676
		colAccent     uint32 = 0xFF0078D4
		colGrayFill   uint32 = 0xFF8C8C8C
		colGrayBg     uint32 = 0xFFF0F0F0
		colGrayBorder uint32 = 0xFF7A7A7A
	)

	pad := max(2, size/8)
	b0 := pad
	b1 := size - 1 - pad
	borderW := 1
	if size >= 24 {
		borderW = 2
	}

	// Slot 1: Unchecked
	fillRect(1, b0, b0, b1, b1, colWhite)
	drawBorder(1, b0, b0, b1, b1, borderW, colBorder)

	// Slot 2: Checked (blue filled box + crisp white checkmark)
	fillRect(2, b0, b0, b1, b1, colAccent)
	boxW := b1 - b0
	p1x, p1y := b0+boxW*22/100, b0+boxW*52/100
	p2x, p2y := b0+boxW*42/100, b0+boxW*74/100
	p3x, p3y := b0+boxW*80/100, b0+boxW*28/100
	strokeR := 0
	if size >= 22 {
		strokeR = 1
	}
	drawThickLine(2, p1x, p1y, p2x, p2y, strokeR, colWhite)
	drawThickLine(2, p2x, p2y, p3x, p3y, strokeR, colWhite)
	if strokeR == 0 {
		drawThickLine(2, p1x, p1y-1, p2x, p2y-1, 0, colWhite)
		drawThickLine(2, p2x, p2y-1, p3x, p3y-1, 0, colWhite)
	}

	// Slot 3: Indeterminate (gray checkbox for partially selected branch)
	fillRect(3, b0, b0, b1, b1, colGrayBg)
	drawBorder(3, b0, b0, b1, b1, borderW, colGrayBorder)
	inPad := max(3, size/4)
	fillRect(3, b0+inPad, b0+inPad, b1-inPad, b1-inPad, colGrayFill)

	win.ImageList_Add(imgList, hbmp, 0)
	win.DeleteObject(win.HGDIOBJ(hbmp))
	return imgList
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
