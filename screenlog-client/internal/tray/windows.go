//go:build windows

package tray

import (
	"bytes"
	"context"
	"encoding/binary"
	"sync"

	"fyne.io/systray"
)

// windowsController implements the notification-area icon.
type windowsController struct {
	mu      sync.Mutex
	state   State
	ready   bool
	status  *systray.MenuItem
	pause   *systray.MenuItem
	version *systray.MenuItem
}

// NewController returns the Windows system tray controller.
func NewController(_ string) Controller { return &windowsController{} }

// Run shows the tray icon and blocks until ctx is canceled or Quit is chosen.
// It must be called from the main goroutine.
func (c *windowsController) Run(ctx context.Context, actions Actions) error {
	done := make(chan struct{})
	systray.Run(func() {
		systray.SetIcon(recordIcon())
		systray.SetTooltip("ScreenLog")
		c.mu.Lock()
		c.status = systray.AddMenuItem("状态：启动中", "")
		c.status.Disable()
		c.pause = systray.AddMenuItem("暂停录制", "")
		systray.AddSeparator()
		open := systray.AddMenuItem("打开回溯", "")
		settings := systray.AddMenuItem("设置…", "")
		systray.AddSeparator()
		c.version = systray.AddMenuItem("版本", "")
		c.version.Disable()
		check := systray.AddMenuItem("检查更新…", "")
		systray.AddSeparator()
		quit := systray.AddMenuItem("退出 ScreenLog", "")
		c.ready = true
		c.render()
		pause := c.pause
		c.mu.Unlock()

		go func() {
			for {
				select {
				case <-done:
					return
				case <-ctx.Done():
					systray.Quit()
					return
				case <-pause.ClickedCh:
					dispatchAction("toggle_pause", actions)
				case <-open.ClickedCh:
					dispatchAction("open_ui", actions)
				case <-settings.ClickedCh:
					dispatchAction("open_settings", actions)
				case <-check.ClickedCh:
					dispatchAction("check_update", actions)
				case <-quit.ClickedCh:
					dispatchAction("quit", actions)
					systray.Quit()
					return
				}
			}
		}()
	}, nil)
	close(done)
	return nil
}

// render applies the current state to the menu; c.mu must be held.
func (c *windowsController) render() {
	if !c.ready {
		return
	}
	st := c.state
	c.status.SetTitle(FormatStatusText(st))
	switch {
	case !st.Running:
		c.pause.SetTitle("此平台暂不支持录制")
		c.pause.Disable()
	case st.Paused:
		c.pause.SetTitle("开始录制")
		c.pause.Enable()
	default:
		c.pause.SetTitle("暂停录制")
		c.pause.Enable()
	}
	title := "版本 " + st.Version
	if st.UpdateText != "" {
		title += " · " + st.UpdateText
	}
	c.version.SetTitle(title)
}

func (c *windowsController) SetPaused(paused bool, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state.Paused, c.state.PauseReason, c.state.StatusText = paused, reason, ""
	c.render()
}

func (c *windowsController) SetState(state State) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state = state
	c.render()
}

// recordIcon draws a red dot as a 32x32 32-bit ICO, avoiding a binary asset.
func recordIcon() []byte {
	const n = 32
	var b bytes.Buffer
	le := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	const header, pixels, mask = 40, n * n * 4, n * 4
	le([]uint16{0, 1, 1})                    // ICONDIR: one icon
	le([]uint8{n, n, 0, 0})                  // entry: size, no palette
	le([]uint16{1, 32})                      // planes, bit depth
	le([]uint32{header + pixels + mask, 22}) // bytes, offset
	le(uint32(header))
	le([]int32{n, n * 2}) // height covers colour and mask
	le([]uint16{1, 32})
	le([]uint32{0, pixels, 0, 0, 0, 0})
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			dx, dy := 2*x-n+1, 2*y-n+1
			if dx*dx+dy*dy <= (n-4)*(n-4) {
				b.Write([]byte{0x36, 0x3b, 0xe5, 0xff}) // BGRA
			} else {
				b.Write([]byte{0, 0, 0, 0})
			}
		}
	}
	b.Write(make([]byte, mask))
	return b.Bytes()
}
