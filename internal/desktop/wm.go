package desktop

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"time"
)

// The window manager uses core X11 requests over the local Unix socket,
// authenticating to Xvfb with the per-session MIT-MAGIC-COOKIE-1 secret.
var xOrder = binary.LittleEndian

const (
	xAtom     = 4
	xCardinal = 6
	xString   = 31
	xWindow   = 33
	xWMName   = 39

	xDestroyNotify    = 17
	xUnmapNotify      = 18
	xMapNotify        = 19
	xMapRequest       = 20
	xConfigureRequest = 23
	xClientMessage    = 33

	xGeometryMask   = 0x0f
	xSibling        = 1 << 5
	xStackMode      = 1 << 6
	xRedirectNotify = (1 << 19) | (1 << 20)
)

func xSocket(display string) string { return "/tmp/.X11-unix/X" + display[1:] }

type windowManager struct {
	conn                       net.Conn
	authCookie                 []byte
	seq                        uint16
	pending                    [][]byte
	want, firstError           error
	root, check, width, height uint32
	atoms                      map[string]uint32
	clients, stacking          []uint32
	active                     uint32
}

func runWM(ctx context.Context, display string, authCookie []byte, ready chan<- error) error {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", xSocket(display))
	if err != nil {
		ready <- err
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	wm := &windowManager{conn: conn, authCookie: authCookie, atoms: make(map[string]uint32)}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	err = wm.setup()
	_ = conn.SetDeadline(time.Time{})
	ready <- err
	if err != nil {
		return err
	}
	for ctx.Err() == nil {
		var event []byte
		if len(wm.pending) > 0 {
			event = wm.pending[0]
			wm.pending = wm.pending[1:]
		} else {
			event, err = wm.readPacket()
			if err != nil {
				return err
			}
		}
		wm.handle(event)
		if wm.want != nil {
			return wm.want
		}
	}
	return ctx.Err()
}

// BuildX11ClientSetup encodes an X11 connection setup packet with optional MIT-MAGIC-COOKIE-1 authentication.
func BuildX11ClientSetup(authName string, authData []byte) []byte {
	return buildX11ClientSetup(authName, authData)
}

func buildX11ClientSetup(authName string, authData []byte) []byte {
	namePad := align4(len(authName))
	dataPad := align4(len(authData))
	hello := make([]byte, 12+namePad+dataPad)
	hello[0] = 'l'
	xOrder.PutUint16(hello[2:], 11)
	xOrder.PutUint16(hello[6:], uint16(len(authName)))
	xOrder.PutUint16(hello[8:], uint16(len(authData)))
	copy(hello[12:], authName)
	copy(hello[12+namePad:], authData)
	return hello
}

func (x *windowManager) setup() error {
	var authName string
	if len(x.authCookie) > 0 {
		authName = xauthProtoName
	}
	hello := buildX11ClientSetup(authName, x.authCookie)
	if _, err := x.conn.Write(hello); err != nil {
		return err
	}
	var setup [8]byte
	if _, err := io.ReadFull(x.conn, setup[:]); err != nil {
		return err
	}
	body := make([]byte, int(x16(setup[6:]))*4)
	if _, err := io.ReadFull(x.conn, body); err != nil {
		return err
	}
	if setup[0] != 1 || len(body) < 32 || body[20] == 0 {
		if setup[0] == 0 {
			reasonLen := min(int(setup[1]), len(body))
			if reason := strings.TrimSpace(string(body[:reasonLen])); reason != "" {
				return fmt.Errorf("Xvfb refused the X11 connection: %s", reason)
			}
		}
		return fmt.Errorf("Xvfb refused the X11 connection")
	}
	screen := 32 + align4(int(x16(body[16:]))) + int(body[21])*8
	if len(body) < screen+24 {
		return fmt.Errorf("invalid X11 screen setup")
	}
	x.root = x32(body[screen:])
	x.width, x.height = uint32(x16(body[screen+20:])), uint32(x16(body[screen+22:]))
	base, mask := x32(body[4:]), x32(body[8:])
	x.check = base | (mask & -mask)

	// Select SubstructureRedirect before advertising EWMH support.
	x.send(2, 0, words(x.root, 1<<11, xRedirectNotify))
	if _, err := x.reply(43, 0, nil); err != nil {
		return err
	}
	if x.firstError != nil {
		return x.firstError
	}
	internal := []string{"UTF8_STRING", "WM_PROTOCOLS", "WM_DELETE_WINDOW", "WM_STATE"}
	supported := []string{
		"_NET_SUPPORTED", "_NET_SUPPORTING_WM_CHECK", "_NET_WM_NAME",
		"_NET_NUMBER_OF_DESKTOPS", "_NET_CURRENT_DESKTOP", "_NET_DESKTOP_GEOMETRY", "_NET_DESKTOP_VIEWPORT", "_NET_WORKAREA",
		"_NET_CLIENT_LIST", "_NET_CLIENT_LIST_STACKING", "_NET_ACTIVE_WINDOW", "_NET_MOVERESIZE_WINDOW", "_NET_CLOSE_WINDOW",
		"_NET_WM_DESKTOP", "_NET_WM_STATE", "_NET_WM_STATE_MAXIMIZED_HORZ", "_NET_WM_STATE_MAXIMIZED_VERT", "_NET_WM_STATE_FULLSCREEN",
		"_NET_WM_WINDOW_TYPE", "_NET_WM_WINDOW_TYPE_NORMAL",
	}
	var supportedAtoms []uint32
	for _, name := range append(internal, supported...) {
		arg := make([]byte, 4+len(name))
		xOrder.PutUint16(arg, uint16(len(name)))
		copy(arg[4:], name)
		response, err := x.reply(16, 0, arg)
		if err != nil {
			return err
		}
		x.atoms[name] = x32(response[8:])
		if name[0] == '_' {
			supportedAtoms = append(supportedAtoms, x.atoms[name])
		}
	}
	var create [28]byte
	xOrder.PutUint32(create[0:], x.check)
	xOrder.PutUint32(create[4:], x.root)
	xOrder.PutUint16(create[8:], 65536-100)
	xOrder.PutUint16(create[10:], 65536-100)
	xOrder.PutUint16(create[12:], 1)
	xOrder.PutUint16(create[14:], 1)
	xOrder.PutUint16(create[18:], 2) // InputOnly
	x.send(1, 0, create[:])
	x.prop(x.check, "_NET_SUPPORTING_WM_CHECK", xWindow, x.check)
	x.property(x.check, x.atoms["_NET_WM_NAME"], x.atoms["UTF8_STRING"], 8, []byte("gemini-ewmh"))
	x.property(x.check, xWMName, xString, 8, []byte("gemini-ewmh"))
	x.prop(x.root, "_NET_SUPPORTING_WM_CHECK", xWindow, x.check)
	x.prop(x.root, "_NET_SUPPORTED", xAtom, supportedAtoms...)
	x.prop(x.root, "_NET_NUMBER_OF_DESKTOPS", xCardinal, 1)
	x.prop(x.root, "_NET_CURRENT_DESKTOP", xCardinal, 0)
	x.prop(x.root, "_NET_DESKTOP_GEOMETRY", xCardinal, x.width, x.height)
	x.prop(x.root, "_NET_DESKTOP_VIEWPORT", xCardinal, 0, 0)
	x.prop(x.root, "_NET_WORKAREA", xCardinal, 0, 0, x.width, x.height)
	children, err := x.reply(15, 0, words(x.root))
	if err != nil {
		return err
	}
	for offset := 32; offset+4 <= len(children); offset += 4 {
		window := x32(children[offset:])
		if x.viewable(window) {
			x.register(window)
		}
	}
	x.syncClients()
	_, err = x.reply(43, 0, nil)
	if err == nil {
		err = x.firstError
	}
	return err
}

func (x *windowManager) handle(ev []byte) {
	switch ev[0] & 127 {
	case xMapRequest:
		window := x32(ev[8:])
		x.send(8, 0, words(window))
		x.register(window)
		x.syncClients()
	case xMapNotify:
		window := x32(ev[8:])
		if ev[12] == 0 && !slices.Contains(x.clients, window) && x.viewable(window) {
			x.register(window)
			x.syncClients()
		}
	case xDestroyNotify, xUnmapNotify:
		window := x32(ev[8:])
		if !slices.Contains(x.clients, window) {
			return
		}
		x.clients = removeWindow(x.clients, window)
		x.stacking = removeWindow(x.stacking, window)
		if x.active == window {
			var next uint32
			if len(x.stacking) != 0 {
				next = x.stacking[len(x.stacking)-1]
			}
			x.focus(next)
		}
		x.syncClients()
	case xConfigureRequest:
		window := x32(ev[8:])
		mask := x16(ev[26:]) & 0x7f
		x.configure(window, mask, [7]uint32{
			uint32(int32(int16(x16(ev[16:])))), uint32(int32(int16(x16(ev[18:])))),
			uint32(x16(ev[20:])), uint32(x16(ev[22:])), uint32(x16(ev[24:])), x32(ev[12:]), uint32(ev[1]),
		})
		if mask&xStackMode != 0 && mask&xSibling == 0 && slices.Contains(x.stacking, window) {
			switch ev[1] {
			case 0:
				x.stacking = append(removeWindow(x.stacking, window), window)
			case 1:
				x.stacking = slices.Insert(removeWindow(x.stacking, window), 0, window)
			}
			x.syncClients()
		}
	case xClientMessage:
		if ev[1] == 32 {
			x.clientMessage(x32(ev[4:]), x32(ev[8:]), ev[12:])
		}
	}
}

func (x *windowManager) clientMessage(window, message uint32, data []byte) {
	if !slices.Contains(x.clients, window) {
		return
	}
	switch message {
	case x.atoms["_NET_ACTIVE_WINDOW"]:
		x.send(8, 0, words(window))
		x.focus(window)
		x.syncClients()
	case x.atoms["_NET_MOVERESIZE_WINDOW"]:
		mask := uint16((x32(data) >> 8) & xGeometryMask)
		values := [7]uint32{x32(data[4:]), x32(data[8:]), x32(data[12:]), x32(data[16:])}
		if mask == 0 {
			mask = 3
			for i := 2; i < 4; i++ {
				if int32(values[i]) > 0 {
					mask |= 1 << i
				}
			}
		}
		values[2] = uint32(max(1, int32(values[2])))
		values[3] = uint32(max(1, int32(values[3])))
		x.configure(window, mask, values)
	case x.atoms["_NET_CLOSE_WINDOW"]:
		protocols := x.getProperty(window, "WM_PROTOCOLS", xAtom)
		if slices.Contains(protocols, x.atoms["WM_DELETE_WINDOW"]) {
			msg := append([]byte{xClientMessage, 32, 0, 0}, words(window, x.atoms["WM_PROTOCOLS"], x.atoms["WM_DELETE_WINDOW"], 0, 0, 0, 0)...)
			x.send(25, 0, append(words(window, 0), msg...))
		} else {
			x.send(113, 0, words(window))
		}
	case x.atoms["_NET_WM_STATE"]:
		x.updateState(window, x32(data), x32(data[4:]), x32(data[8:]))
	}
}

func (x *windowManager) updateState(window, action, first, second uint32) {
	current := x.getProperty(window, "_NET_WM_STATE", xAtom)
	for _, atom := range []uint32{first, second} {
		if atom == 0 {
			continue
		}
		has := slices.Contains(current, atom)
		if has && (action == 0 || action == 2) {
			current = removeWindow(current, atom)
		} else if !has && (action == 1 || action == 2) {
			current = append(current, atom)
		}
	}
	x.prop(window, "_NET_WM_STATE", xAtom, current...)
	if slices.Contains(current, x.atoms["_NET_WM_STATE_FULLSCREEN"]) ||
		(slices.Contains(current, x.atoms["_NET_WM_STATE_MAXIMIZED_HORZ"]) && slices.Contains(current, x.atoms["_NET_WM_STATE_MAXIMIZED_VERT"])) {
		x.configure(window, xGeometryMask, [7]uint32{0, 0, x.width, x.height})
	}
}

func (x *windowManager) viewable(window uint32) bool {
	if window == x.check {
		return false
	}
	reply, err := x.reply(3, 0, words(window))
	return err == nil && reply[26] == 2 && reply[27] == 0 && x16(reply[12:]) == 1
}

func (x *windowManager) register(window uint32) {
	if !slices.Contains(x.clients, window) {
		x.clients = append(x.clients, window)
	}
	x.prop(window, "_NET_WM_DESKTOP", xCardinal, 0)
	x.prop(window, "WM_STATE", x.atoms["WM_STATE"], 1, 0)
	x.focus(window)
}

func (x *windowManager) focus(window uint32) {
	x.active = window
	if window == 0 {
		window = x.root
	} else {
		x.configure(window, xStackMode, [7]uint32{}) // Above
		x.stacking = append(removeWindow(x.stacking, window), window)
	}
	x.send(42, 2, words(window, 0)) // RevertToPointerRoot, CurrentTime
}

func (x *windowManager) syncClients() {
	x.prop(x.root, "_NET_CLIENT_LIST", xWindow, x.clients...)
	x.prop(x.root, "_NET_CLIENT_LIST_STACKING", xWindow, x.stacking...)
	x.prop(x.root, "_NET_ACTIVE_WINDOW", xWindow, x.active)
}

func (x *windowManager) configure(window uint32, mask uint16, values [7]uint32) {
	args := []uint32{window, uint32(mask)}
	for i, val := range values {
		if mask&(1<<i) != 0 {
			args = append(args, val)
		}
	}
	x.send(12, 0, words(args...))
}

func (x *windowManager) prop(window uint32, name string, kind uint32, data ...uint32) {
	x.property(window, x.atoms[name], kind, 32, words(data...))
}

func (x *windowManager) property(window, atom, kind uint32, format byte, data []byte) {
	args := words(window, atom, kind, uint32(format), uint32(len(data)/(int(format)/8)))
	x.send(18, 0, append(args, data...))
}

func (x *windowManager) getProperty(window uint32, name string, kind uint32) []uint32 {
	reply, err := x.reply(20, 0, words(window, x.atoms[name], kind, 0, 256))
	if err != nil || reply[1] != 32 {
		return nil
	}
	values := make([]uint32, min(int(x32(reply[16:])), (len(reply)-32)/4))
	for i := range values {
		values[i] = x32(reply[32+i*4:])
	}
	return values
}

func (x *windowManager) send(opcode, detail byte, args []byte) {
	if x.want != nil {
		return
	}
	packet := make([]byte, 4+align4(len(args)))
	packet[0], packet[1] = opcode, detail
	xOrder.PutUint16(packet[2:], uint16(len(packet)/4))
	copy(packet[4:], args)
	_, x.want = x.conn.Write(packet)
	x.seq++
}

func (x *windowManager) reply(opcode, detail byte, args []byte) ([]byte, error) {
	x.send(opcode, detail, args)
	for x.want == nil {
		packet, err := x.readPacket()
		if err != nil {
			x.want = err
			break
		}
		switch packet[0] {
		case 0:
			err = fmt.Errorf("X11 error %d for request %d", packet[1], packet[10])
			if x16(packet[2:]) == x.seq {
				return nil, err
			}
			if x.firstError == nil {
				x.firstError = err
			}
		case 1:
			return packet, nil
		default:
			if len(x.pending) >= 4096 {
				x.want = fmt.Errorf("too many pending X11 events")
				break
			}
			x.pending = append(x.pending, packet)
		}
	}
	return nil, x.want
}

func (x *windowManager) readPacket() ([]byte, error) {
	packet := make([]byte, 32)
	if _, err := io.ReadFull(x.conn, packet); err != nil {
		return nil, err
	}
	if packet[0] == 1 || packet[0]&127 == 35 { // Reply or GenericEvent
		size := x32(packet[4:])
		if size > 1<<18 {
			return nil, fmt.Errorf("X11 reply exceeds one MiB")
		}
		packet = append(packet, make([]byte, int(size)*4)...)
		if _, err := io.ReadFull(x.conn, packet[32:]); err != nil {
			return nil, err
		}
	}
	return packet, nil
}

func x32(data []byte) uint32 { return xOrder.Uint32(data) }
func x16(data []byte) uint16 { return xOrder.Uint16(data) }
func align4(size int) int    { return (size + 3) &^ 3 }

func words(values ...uint32) []byte {
	data := make([]byte, 4*len(values))
	for i, v := range values {
		xOrder.PutUint32(data[i*4:], v)
	}
	return data
}

func removeWindow(list []uint32, window uint32) []uint32 {
	if i := slices.Index(list, window); i >= 0 {
		list = slices.Delete(list, i, i+1)
	}
	return list
}
