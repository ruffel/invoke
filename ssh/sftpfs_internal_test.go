package ssh

import (
	"encoding/binary"
	"io"
	"testing"

	"github.com/pkg/sftp"
	"github.com/ruffel/invoke"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SFTP packet types and the status this server answers with (the SFTP
// version 3 draft, sections 3 and 7).
const (
	fxpInit          = 1
	fxpVersion       = 2
	fxpStatus        = 101
	fxOpUnsupported  = 8
	sftpVersionThree = 3
)

// TestRenameReportsAMissingPosixRenameExtension checks that a server
// without posix-rename@openssh.com fails the rename as unsupported, naming
// the extension, rather than with the bare status code it answers with.
func TestRenameReportsAMissingPosixRenameExtension(t *testing.T) {
	t.Parallel()

	client := unsupportingSFTPClient(t)

	err := sftpFS{client: client}.Rename("/tmp/.invoke-x.tmp", "/tmp/x")

	require.ErrorIs(t, err, invoke.ErrNotSupported)
	assert.Contains(t, err.Error(), posixRenameExtension, "the error must name what the server lacks")
}

// unsupportingSFTPClient returns a client talking to a server that
// completes the version handshake, advertising no extensions, and then
// answers every request as an operation it does not support.
func unsupportingSFTPClient(t *testing.T) *sftp.Client {
	t.Helper()

	toServer, fromClient := io.Pipe()
	toClient, fromServer := io.Pipe()

	go serveUnsupported(toServer, fromServer)

	client, err := sftp.NewClientPipe(toClient, fromClient)
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = client.Close()
		_ = toServer.Close()
		_ = fromServer.Close()
	})

	return client
}

// serveUnsupported answers INIT with VERSION 3 and anything else with
// SSH_FX_OP_UNSUPPORTED, until the client goes.
func serveUnsupported(r io.Reader, w io.WriteCloser) {
	defer func() { _ = w.Close() }()

	for {
		var length uint32
		if err := binary.Read(r, binary.BigEndian, &length); err != nil {
			return
		}

		body := make([]byte, length)
		if _, err := io.ReadFull(r, body); err != nil || len(body) == 0 {
			return
		}

		var reply []byte

		if body[0] == fxpInit {
			reply = binary.BigEndian.AppendUint32([]byte{fxpVersion}, sftpVersionThree)
		} else {
			// Every other request carries its id right after the type.
			reply = append([]byte{fxpStatus}, body[1:5]...)
			reply = binary.BigEndian.AppendUint32(reply, fxOpUnsupported)
			reply = binary.BigEndian.AppendUint32(reply, 0) // message
			reply = binary.BigEndian.AppendUint32(reply, 0) // language tag
		}

		packet := binary.BigEndian.AppendUint32(nil, uint32(len(reply))) //nolint:gosec // A few bytes.
		if _, err := w.Write(append(packet, reply...)); err != nil {
			return
		}
	}
}
