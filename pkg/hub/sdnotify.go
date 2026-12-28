package hub

import (
	"net"
	"os"
	"strings"
)

// sdNotify sends a systemd sd_notify payload to NOTIFY_SOCKET over unixgram.
// When NOTIFY_SOCKET is unset or empty, it is a graceful no-op and returns nil.
func sdNotify(payload string) error {
	socketPath := strings.TrimSpace(os.Getenv("NOTIFY_SOCKET"))
	if socketPath == "" {
		return nil
	}
	conn, err := net.Dial("unixgram", socketPath)
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.Write([]byte(payload))
	return err
}

// NotifyReady notifies systemd (when running under Type=notify with
// NOTIFY_SOCKET set) that the daemon is ready to accept connections.
// If status is non-empty, a STATUS=<status> line is included.
func NotifyReady(status string) error {
	payload := "READY=1"
	if cleaned := sanitizeNotifyStatus(status); cleaned != "" {
		payload += "\nSTATUS=" + cleaned
	}
	return sdNotify(payload)
}

// NotifyStopping notifies systemd that the daemon is beginning its shutdown
// sequence.
func NotifyStopping() error {
	return sdNotify("STOPPING=1")
}

func sanitizeNotifyStatus(status string) string {
	status = strings.ReplaceAll(status, "\r", " ")
	status = strings.ReplaceAll(status, "\n", " ")
	return strings.TrimSpace(status)
}
