package main

// Cover art for terminals that speak Kitty's graphics protocol.

import (
	"encoding/base64"
	"fmt"
	"os"
	"strconv"
	"strings"
)

const artImageID = 70707

func kittySupported() bool {
	switch strings.ToLower(os.Getenv("EKTARA_ART")) {
	case "off", "none", "blocky", "braille", "text":
		return false
	case "on", "image", "kitty", "graphics":
		return true
	}
	if os.Getenv("KITTY_WINDOW_ID") != "" {
		return true
	}
	switch os.Getenv("TERM_PROGRAM") {
	case "WezTerm", "wezterm", "ghostty", "Ghostty", "kitty":
		return true
	}
	return strings.Contains(os.Getenv("TERM"), "kitty")
}

func artImageClear() string {
	return "\x1b_Ga=d,d=I,i=" + strconv.Itoa(artImageID) + ",q=2\x1b\\"
}

// artImagePlace draws png in a cols by rows box at col,row, leaving the cursor
// where it was. z=1 keeps it above the panel background; C=1 stops Kitty moving
// the cursor.
func artImagePlace(col, row, cols, rows int, png []byte) string {
	data := base64.StdEncoding.EncodeToString(png)

	var b strings.Builder
	b.WriteString("\x1b7")
	fmt.Fprintf(&b, "\x1b[%d;%dH", row+1, col+1)

	for first := true; len(data) > 0; first = false {
		n := min(len(data), 4096)
		part := data[:n]
		data = data[n:]

		more := 0
		if len(data) > 0 {
			more = 1
		}
		if first {
			fmt.Fprintf(&b, "\x1b_Ga=T,f=100,i=%d,q=2,C=1,z=1,c=%d,r=%d,m=%d;%s\x1b\\",
				artImageID, cols, rows, more, part)
		} else {
			fmt.Fprintf(&b, "\x1b_Gm=%d;%s\x1b\\", more, part)
		}
	}

	b.WriteString("\x1b8")
	return b.String()
}
