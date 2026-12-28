package autostart

// Manager toggles OS-level launch-at-login registration for screenlog-client.
type Manager interface {
	Supported() bool
	Enabled() (bool, error)
	SetEnabled(enabled bool, execPath string, args []string) error
	Path() string
}

// New returns the platform-native launch-at-login manager.
func New() Manager {
	return newPlatformManager()
}
