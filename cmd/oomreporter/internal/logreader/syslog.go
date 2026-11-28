package logreader

// syslog(2)'s actions, from include/linux/syslog.h.
const (
	actionReadAll    = 3
	actionSizeBuffer = 10
)

// readAll is the kernel's whole log, read by klogctl, a call shaped as syslog(2).
func readAll(klogctl func(action int, buf []byte) (int, error)) (string, error) {
	size, err := klogctl(actionSizeBuffer, nil)
	if err != nil {
		return "", err
	}
	buf := make([]byte, size)
	n, err := klogctl(actionReadAll, buf)
	if err != nil {
		return "", err
	}
	return string(buf[:n]), nil
}
