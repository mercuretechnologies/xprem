package middleware

import (
	"io"
	"regexp"
)

// The port is required: without it a four-part version number would match.
var peerAddressPattern = regexp.MustCompile(`(?:\[[0-9A-Fa-f:.]+(?:%[^\]\s]+)?\]|(?:\d+\.){3}\d+):\d+`)

type peerAddressRedactor struct {
	output io.Writer
}

func RedactPeerAddresses(output io.Writer) io.Writer {
	return peerAddressRedactor{output: output}
}

func (r peerAddressRedactor) Write(line []byte) (int, error) {
	if _, err := r.output.Write(peerAddressPattern.ReplaceAll(line, []byte("REDACTED"))); err != nil {
		return 0, err
	}
	return len(line), nil
}
