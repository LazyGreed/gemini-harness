package desktop

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	XauthFileName  = "Xauthority"
	XauthProtoName = "MIT-MAGIC-COOKIE-1"
	XauthCookieLen = 16

	XauthFamilyLocal uint16 = 0x0100 // FamilyLocal (256)
	XauthFamilyWild  uint16 = 0xFFFF // FamilyWild (65535)

	xauthFileName    = XauthFileName
	xauthProtoName   = XauthProtoName
	xauthCookieLen   = XauthCookieLen
	xauthFamilyLocal = XauthFamilyLocal
	xauthFamilyWild  = XauthFamilyWild
)

// XauthRecord represents a parsed MIT-MAGIC-COOKIE-1 Xauthority record.
type XauthRecord struct {
	Family  uint16
	Address string
	Display string
	Name    string
	Data    []byte
}

type xauthRecord = XauthRecord

func appendXauthField(dst []byte, data []byte) []byte {
	dst = binary.BigEndian.AppendUint16(dst, uint16(len(data)))
	return append(dst, data...)
}

func encodeXauthRecord(rec xauthRecord) []byte {
	size := 2 + (2 + len(rec.Address)) + (2 + len(rec.Display)) + (2 + len(rec.Name)) + (2 + len(rec.Data))
	buf := make([]byte, 0, size)
	buf = binary.BigEndian.AppendUint16(buf, rec.Family)
	buf = appendXauthField(buf, []byte(rec.Address))
	buf = appendXauthField(buf, []byte(rec.Display))
	buf = appendXauthField(buf, []byte(rec.Name))
	buf = appendXauthField(buf, rec.Data)
	return buf
}

// encodeXauthority serializes MIT-MAGIC-COOKIE-1 records for display (e.g. ":99")
// in standard big-endian Xauthority binary format. It writes a FamilyLocal record
// when hostname is non-empty and always includes a FamilyWild record so both
// libXau/libxcb and Xvfb authenticate cleanly on local Unix sockets.
func encodeXauthority(hostname, display string, cookie []byte) ([]byte, error) {
	if len(cookie) != xauthCookieLen {
		return nil, fmt.Errorf("Xauthority cookie must be %d bytes, got %d", xauthCookieLen, len(cookie))
	}
	displayNum := strings.TrimPrefix(display, ":")
	if displayNum == "" || strings.Contains(displayNum, ":") {
		return nil, fmt.Errorf("invalid X11 display %q", display)
	}
	var out []byte
	if hostname != "" {
		out = append(out, encodeXauthRecord(xauthRecord{
			Family:  xauthFamilyLocal,
			Address: hostname,
			Display: displayNum,
			Name:    xauthProtoName,
			Data:    cookie,
		})...)
	}
	out = append(out, encodeXauthRecord(xauthRecord{
		Family:  xauthFamilyWild,
		Address: "",
		Display: displayNum,
		Name:    xauthProtoName,
		Data:    cookie,
	})...)
	return out, nil
}

// ParseXauthority parses binary Xauthority records.
func ParseXauthority(data []byte) ([]XauthRecord, error) {
	return parseXauthority(data)
}

func parseXauthority(data []byte) ([]xauthRecord, error) {
	var records []xauthRecord
	rem := data
	readField := func() ([]byte, error) {
		if len(rem) < 2 {
			return nil, errors.New("truncated Xauthority field length")
		}
		n := int(binary.BigEndian.Uint16(rem[:2]))
		rem = rem[2:]
		if len(rem) < n {
			return nil, errors.New("truncated Xauthority field payload")
		}
		val := make([]byte, n)
		copy(val, rem[:n])
		rem = rem[n:]
		return val, nil
	}
	for len(rem) > 0 {
		if len(rem) < 2 {
			return nil, errors.New("truncated Xauthority family")
		}
		family := binary.BigEndian.Uint16(rem[:2])
		rem = rem[2:]
		addr, err := readField()
		if err != nil {
			return nil, err
		}
		disp, err := readField()
		if err != nil {
			return nil, err
		}
		name, err := readField()
		if err != nil {
			return nil, err
		}
		cookie, err := readField()
		if err != nil {
			return nil, err
		}
		records = append(records, xauthRecord{
			Family:  family,
			Address: string(addr),
			Display: string(disp),
			Name:    string(name),
			Data:    cookie,
		})
	}
	return records, nil
}

// CreateXauthority generates a fresh 16-byte random MIT-MAGIC-COOKIE-1 Xauthority
// file (mode 0600, no symlinks) inside the 0700 private runtimeDir.
func CreateXauthority(runtimeDir, display string) (string, []byte, error) {
	return createXauthority(runtimeDir, display)
}

// createXauthority generates a fresh 16-byte random MIT-MAGIC-COOKIE-1 Xauthority
// file (mode 0600, no symlinks) inside the 0700 private runtimeDir.
func createXauthority(runtimeDir, display string) (string, []byte, error) {
	cookie := make([]byte, xauthCookieLen)
	if _, err := rand.Read(cookie); err != nil {
		return "", nil, fmt.Errorf("generate Xauthority cookie: %w", err)
	}
	hostname, _ := os.Hostname()
	encoded, err := encodeXauthority(hostname, display, cookie)
	if err != nil {
		return "", nil, err
	}
	dir, err := privateDir(runtimeDir, false)
	if err != nil {
		return "", nil, err
	}
	defer dir.Close()
	if err := syscall.Unlinkat(int(dir.Fd()), xauthFileName); err != nil && !errors.Is(err, syscall.ENOENT) {
		return "", nil, fmt.Errorf("clear stale Xauthority: %w", err)
	}
	if err := writeNew(dir, xauthFileName, encoded); err != nil {
		return "", nil, fmt.Errorf("write Xauthority: %w", err)
	}
	return filepath.Join(runtimeDir, xauthFileName), cookie, nil
}
