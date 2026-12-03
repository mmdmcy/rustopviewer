//go:build linux

package main

// The virtual keyboard's keymap. zwp_virtual_keyboard_v1 types key codes
// and needs an XKB keymap that says what each code means. RustOp Viewer
// writes its own: a US layout on the Linux key codes (so shortcuts and
// key-code bindings see the usual keys), and a few spare codes that take
// any other character the viewer sends, the keymap sent again when one
// changes meaning. Modifiers are sent with each change, as the protocol
// asks.

import (
	"fmt"
	"strings"
)

// usKeys are the US layout's keys: Linux key code, then the keysyms
// without and with Shift.
var usKeys = []struct {
	code        uint32
	plain, shif rune
}{
	{2, '1', '!'}, {3, '2', '@'}, {4, '3', '#'}, {5, '4', '$'}, {6, '5', '%'},
	{7, '6', '^'}, {8, '7', '&'}, {9, '8', '*'}, {10, '9', '('}, {11, '0', ')'},
	{12, '-', '_'}, {13, '=', '+'},
	{16, 'q', 'Q'}, {17, 'w', 'W'}, {18, 'e', 'E'}, {19, 'r', 'R'}, {20, 't', 'T'},
	{21, 'y', 'Y'}, {22, 'u', 'U'}, {23, 'i', 'I'}, {24, 'o', 'O'}, {25, 'p', 'P'},
	{26, '[', '{'}, {27, ']', '}'},
	{30, 'a', 'A'}, {31, 's', 'S'}, {32, 'd', 'D'}, {33, 'f', 'F'}, {34, 'g', 'G'},
	{35, 'h', 'H'}, {36, 'j', 'J'}, {37, 'k', 'K'}, {38, 'l', 'L'},
	{39, ';', ':'}, {40, '\'', '"'}, {41, '`', '~'}, {43, '\\', '|'},
	{44, 'z', 'Z'}, {45, 'x', 'X'}, {46, 'c', 'C'}, {47, 'v', 'V'}, {48, 'b', 'B'},
	{49, 'n', 'N'}, {50, 'm', 'M'}, {51, ',', '<'}, {52, '.', '>'}, {53, '/', '?'},
	{57, ' ', 0},
}

// namedKeyCodes are the named keys (keys.go's keysyms) on Linux key codes,
// with their XKB names.
var namedKeyCodes = []struct {
	sym  uint32
	code uint32
	name string
}{
	{0xff1b, 1, "Escape"}, {0xff08, 14, "BackSpace"}, {0xff09, 15, "Tab"}, {0xff0d, 28, "Return"},
	{0xffe3, 29, "Control_L"}, {0xffe1, 42, "Shift_L"}, {0xffe9, 56, "Alt_L"}, {0xffe5, 58, "Caps_Lock"},
	{0xffbe, 59, "F1"}, {0xffbf, 60, "F2"}, {0xffc0, 61, "F3"}, {0xffc1, 62, "F4"}, {0xffc2, 63, "F5"},
	{0xffc3, 64, "F6"}, {0xffc4, 65, "F7"}, {0xffc5, 66, "F8"}, {0xffc6, 67, "F9"}, {0xffc7, 68, "F10"},
	{0xff7f, 69, "Num_Lock"}, {0xff14, 70, "Scroll_Lock"}, {0xffc8, 87, "F11"}, {0xffc9, 88, "F12"},
	{0xff61, 99, "Print"}, {0xfe03, 100, "ISO_Level3_Shift"},
	{0xff50, 102, "Home"}, {0xff52, 103, "Up"}, {0xff55, 104, "Prior"}, {0xff51, 105, "Left"},
	{0xff53, 106, "Right"}, {0xff57, 107, "End"}, {0xff54, 108, "Down"}, {0xff56, 109, "Next"},
	{0xff63, 110, "Insert"}, {0xffff, 111, "Delete"}, {0xff13, 119, "Pause"},
	{0xffeb, 125, "Super_L"}, {0xff67, 127, "Menu"},
}

// spareCodes are Linux key codes no keyboard here has (F13 to F24 and the
// unused codes after them), for characters off the US layout.
var spareCodes = []uint32{183, 184, 185, 186, 187, 188, 189, 190, 191, 192, 193, 194, 195, 196, 197, 198, 199}

// Modifier masks: XKB's real modifiers in their fixed order.
const (
	modShift   = 1 << 0
	modLock    = 1 << 1
	modControl = 1 << 2
	modAlt     = 1 << 3 // Mod1
	modNum     = 1 << 4 // Mod2
	modSuper   = 1 << 6 // Mod4
	modLevel3  = 1 << 7 // Mod5
)

// modifierOf is the modifier a keysym holds while pressed.
var modifierOf = map[uint32]uint32{0xffe1: modShift, 0xffe3: modControl, 0xffe9: modAlt, 0xffeb: modSuper, 0xfe03: modLevel3}

// keyRef on a Wayland keymap: a Linux key code and whether its keysym
// needs Shift.
type wlKey struct {
	code    uint32
	shifted bool
}

// keymap is the virtual keyboard's layout: the fixed keys and what the
// spare codes type now.
type keymap struct {
	fixed map[uint32]wlKey
	spare []uint32 // keysym on each spare code, 0 when free
	next  int      // the spare code to take next, round robin
}

func newKeymap() *keymap {
	k := &keymap{fixed: map[uint32]wlKey{}, spare: make([]uint32, len(spareCodes))}
	for _, key := range usKeys {
		if _, ok := k.fixed[uint32(key.plain)]; !ok {
			k.fixed[uint32(key.plain)] = wlKey{code: key.code}
		}
		if key.shif != 0 {
			k.fixed[uint32(key.shif)] = wlKey{code: key.code, shifted: true}
		}
	}
	for _, key := range namedKeyCodes {
		k.fixed[key.sym] = wlKey{code: key.code}
	}
	return k
}

// lookup finds the key for a keysym, giving it a spare code when the
// layout has none; changed says the keymap must be sent again.
func (k *keymap) lookup(sym uint32, pressed map[uint32]bool) (key wlKey, changed bool, ok bool) {
	if key, ok := k.fixed[sym]; ok {
		return key, false, true
	}
	if keysymName(sym) == "" {
		return wlKey{}, false, false
	}
	for i, s := range k.spare {
		if s == sym {
			return wlKey{code: spareCodes[i]}, false, true
		}
	}
	// Take the next spare code not held down.
	for range k.spare {
		i := k.next
		k.next = (k.next + 1) % len(k.spare)
		if !pressed[spareCodes[i]] {
			k.spare[i] = sym
			return wlKey{code: spareCodes[i]}, true, true
		}
	}
	return wlKey{}, false, false
}

// keysymName is a keysym as an XKB keymap spells it: its name for a named
// key, U+code for a character ("U20AC"), "" for neither.
func keysymName(sym uint32) string {
	for _, key := range namedKeyCodes {
		if key.sym == sym {
			return key.name
		}
	}
	var r uint32
	switch {
	case sym >= 0x20 && sym <= 0x7e, sym >= 0xa0 && sym <= 0xff:
		r = sym
	case sym > 0x01000100 && sym <= 0x0110ffff:
		r = sym - 0x01000000
	default:
		return ""
	}
	return fmt.Sprintf("U%04X", r)
}

// text writes the keymap in XKB's text format, ending in a NUL as the
// protocol's keymaps do.
func (k *keymap) text() string {
	var b strings.Builder
	b.WriteString("xkb_keymap {\nxkb_keycodes \"rustopviewer\" {\n\tminimum = 8;\n\tmaximum = 255;\n")
	codes := map[uint32]bool{}
	for _, key := range usKeys {
		codes[key.code] = true
	}
	for _, key := range namedKeyCodes {
		codes[key.code] = true
	}
	for _, c := range spareCodes {
		codes[c] = true
	}
	for c := uint32(0); c < 256; c++ {
		if codes[c] {
			fmt.Fprintf(&b, "\t<K%d> = %d;\n", c, c+8)
		}
	}
	b.WriteString("};\n")
	b.WriteString(`xkb_types "rustopviewer" {
	type "ONE_LEVEL" { modifiers = none; level_name[Level1] = "Any"; };
	type "TWO_LEVEL" { modifiers = Shift; map[Shift] = Level2; level_name[Level1] = "Base"; level_name[Level2] = "Shift"; };
	type "ALPHABETIC" { modifiers = Shift+Lock; map[Shift] = Level2; map[Lock] = Level2; level_name[Level1] = "Base"; level_name[Level2] = "Caps"; };
};
xkb_compatibility "rustopviewer" {
	interpret Shift_L { action = SetMods(modifiers=Shift); };
	interpret Control_L { action = SetMods(modifiers=Control); };
	interpret Alt_L { action = SetMods(modifiers=Mod1); };
	interpret Super_L { action = SetMods(modifiers=Mod4); };
	interpret ISO_Level3_Shift { action = SetMods(modifiers=Mod5); };
	interpret Caps_Lock { action = LockMods(modifiers=Lock); };
	interpret Num_Lock { action = LockMods(modifiers=Mod2); };
};
xkb_symbols "rustopviewer" {
`)
	for _, key := range usKeys {
		switch {
		case key.shif == 0:
			fmt.Fprintf(&b, "\tkey <K%d> { type = \"ONE_LEVEL\", [ %s ] };\n", key.code, keysymName(uint32(key.plain)))
		case key.plain >= 'a' && key.plain <= 'z':
			fmt.Fprintf(&b, "\tkey <K%d> { type = \"ALPHABETIC\", [ %s, %s ] };\n", key.code, keysymName(uint32(key.plain)), keysymName(uint32(key.shif)))
		default:
			fmt.Fprintf(&b, "\tkey <K%d> { type = \"TWO_LEVEL\", [ %s, %s ] };\n", key.code, keysymName(uint32(key.plain)), keysymName(uint32(key.shif)))
		}
	}
	for _, key := range namedKeyCodes {
		fmt.Fprintf(&b, "\tkey <K%d> { type = \"ONE_LEVEL\", [ %s ] };\n", key.code, key.name)
	}
	for i, sym := range k.spare {
		if sym != 0 {
			fmt.Fprintf(&b, "\tkey <K%d> { type = \"ONE_LEVEL\", [ %s ] };\n", spareCodes[i], keysymName(sym))
		}
	}
	b.WriteString("\tmodifier_map Shift { <K42> };\n\tmodifier_map Lock { <K58> };\n\tmodifier_map Control { <K29> };\n")
	b.WriteString("\tmodifier_map Mod1 { <K56> };\n\tmodifier_map Mod2 { <K69> };\n\tmodifier_map Mod4 { <K125> };\n\tmodifier_map Mod5 { <K100> };\n")
	b.WriteString("};\n};\n\x00")
	return b.String()
}

// virtualKeyboard types keysyms on a zwp_virtual_keyboard_v1.
type virtualKeyboard struct {
	c       *wlConn
	id      uint32
	keymap  *keymap
	pressed map[uint32]bool // key codes held down
	wrapped map[uint32]bool // key codes pressed with a Shift of our own
	mods    uint32          // depressed modifiers
	locked  uint32          // locked modifiers (Caps Lock)
}

func newVirtualKeyboard(c *wlConn, id uint32) *virtualKeyboard {
	return &virtualKeyboard{c: c, id: id, keymap: newKeymap(), pressed: map[uint32]bool{}, wrapped: map[uint32]bool{}}
}

// upload sends the keymap in a shared file (format 1: xkb_v1).
func (v *virtualKeyboard) upload() error {
	text := v.keymap.text()
	f, err := sharedFile(len(text))
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte(text), 0); err != nil {
		return err
	}
	return v.c.send(v.id, 0, new(wlRequest).uint(1).fd(int(f.Fd())).uint(uint32(len(text))))
}

func (v *virtualKeyboard) sendKey(time, code uint32, down bool) error {
	state := uint32(0)
	if down {
		state = 1
		v.pressed[code] = true
	} else {
		delete(v.pressed, code)
	}
	return v.c.send(v.id, 1, new(wlRequest).uint(time).uint(code).uint(state))
}

func (v *virtualKeyboard) sendModifiers() error {
	return v.c.send(v.id, 2, new(wlRequest).uint(v.mods).uint(0).uint(v.locked).uint(0))
}

// key presses or releases the key for a keysym, holding Shift for a
// symbol on a shifted key (unless Shift is held already), as the X11 host
// does. A key the layout lacks gets a spare code first.
func (v *virtualKeyboard) key(time, sym uint32, down, shiftHeld bool) error {
	key, changed, ok := v.keymap.lookup(sym, v.pressed)
	if !ok {
		return nil // nothing types it
	}
	if changed {
		if err := v.upload(); err != nil {
			return err
		}
	}
	if mod, isMod := modifierOf[sym]; isMod {
		if err := v.sendKey(time, key.code, down); err != nil {
			return err
		}
		if down {
			v.mods |= mod
		} else {
			v.mods &^= mod
		}
		return v.sendModifiers()
	}
	if sym == 0xffe5 && down { // Caps Lock toggles
		v.locked ^= modLock
		if err := v.sendKey(time, key.code, true); err != nil {
			return err
		}
		return v.sendModifiers()
	}
	wrap := down && key.shifted && !shiftHeld && v.mods&modShift == 0
	if !down {
		wrap = v.wrapped[key.code]
		delete(v.wrapped, key.code)
	}
	if wrap && down {
		v.wrapped[key.code] = true
		v.mods |= modShift
		if err := v.sendKey(time, 42, true); err != nil {
			return err
		}
		if err := v.sendModifiers(); err != nil {
			return err
		}
	}
	err := v.sendKey(time, key.code, down)
	if wrap && !down {
		v.mods &^= modShift
		if err2 := v.sendKey(time, 42, false); err == nil {
			err = err2
		}
		if err2 := v.sendModifiers(); err == nil {
			err = err2
		}
	}
	return err
}
