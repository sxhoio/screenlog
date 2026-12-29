package tray

import "context"

// Actions maps user clicks in the menu bar / system tray icon.
type Actions struct {
	OnTogglePause     func()
	OnOpenUI          func()
	OnOpenSettings    func()
	OnOpenConfig      func() // kept for backwards compatibility; fallback when OnOpenSettings is nil
	OnToggleAutostart func()
	OnCheckUpdate     func()
	OnQuit            func()
}

// State describes what the tray icon and menu items display.
type State struct {
	Running     bool   `json:"running"`
	Paused      bool   `json:"paused"`
	PauseReason string `json:"reason,omitempty"`
	Autostart   bool   `json:"autostart"`
	StatusText  string `json:"status_text,omitempty"`
	Version     string `json:"version,omitempty"`
	UpdateText  string `json:"update_text,omitempty"`

	AutostartSupported bool `json:"autostart_supported"`
}

// Controller manages the native macOS menu bar or Windows system tray icon.
type Controller interface {
	Run(ctx context.Context, actions Actions) error
	SetPaused(paused bool, reason string)
}

// StatefulController is an optional extension allowing full tray menu sync.
type StatefulController interface {
	Controller
	SetState(state State)
}

// FormatStatusText returns a concise Chinese status line for the tray header.
func FormatStatusText(s State) string {
	if s.StatusText != "" {
		return s.StatusText
	}
	if !s.Running {
		return "状态：未开启录制"
	}
	if s.Paused {
		switch s.PauseReason {
		case "user":
			return "状态：已暂停（手动）"
		case "lock":
			return "状态：已暂停（锁屏）"
		case "display_off":
			return "状态：已暂停（息屏）"
		case "sleep":
			return "状态：已暂停（休眠）"
		case "excluded_app":
			return "状态：已暂停（隐私应用）"
		case "disk_full":
			return "状态：已暂停（磁盘保护）"
		default:
			if s.PauseReason != "" {
				return "状态：已暂停（" + s.PauseReason + "）"
			}
			return "状态：已暂停"
		}
	}
	return "状态：录制中"
}

// ipcCommand is sent from Go to the native helper process over stdin.
type ipcCommand struct {
	Cmd        string `json:"cmd"`
	Running    bool   `json:"running"`
	Paused     bool   `json:"paused"`
	Reason     string `json:"reason,omitempty"`
	Autostart  bool   `json:"autostart"`
	StatusText string `json:"status_text,omitempty"`
	Version    string `json:"version,omitempty"`
	UpdateText string `json:"update_text,omitempty"`
}

// ipcEvent is emitted from the native helper process over stdout.
type ipcEvent struct {
	Event  string `json:"event"`
	Action string `json:"action,omitempty"`
	Error  string `json:"error,omitempty"`
}

func dispatchAction(action string, actions Actions) bool {
	switch action {
	case "toggle_pause":
		if actions.OnTogglePause != nil {
			actions.OnTogglePause()
		}
	case "open_ui":
		if actions.OnOpenUI != nil {
			actions.OnOpenUI()
		}
	case "open_settings":
		if actions.OnOpenSettings != nil {
			actions.OnOpenSettings()
		} else if actions.OnOpenConfig != nil {
			actions.OnOpenConfig()
		}
	case "toggle_autostart":
		if actions.OnToggleAutostart != nil {
			actions.OnToggleAutostart()
		}
	case "check_update":
		if actions.OnCheckUpdate != nil {
			actions.OnCheckUpdate()
		}
	case "quit":
		if actions.OnQuit != nil {
			actions.OnQuit()
		}
		return true
	}
	return false
}
