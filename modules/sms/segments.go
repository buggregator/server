package sms

import (
	"strings"
	"unicode/utf16"
)

// The GSM 03.38 alphabet. A character of the extension table takes two of the
// message's 160 places.
const (
	gsmBasic = "@£$¥èéùìòÇ\nØø\rÅåΔ_ΦΓΛΩΠΨΣΘΞÆæßÉ !\"#¤%&'()*+,-./0123456789:;<=>?" +
		"¡ABCDEFGHIJKLMNOPQRSTUVWXYZÄÖÑÜ§¿abcdefghijklmnopqrstuvwxyzäöñüà"
	gsmExtension = "\f^{}\\[~]|€"
)

// segments counts the SMS a text is sent as: 160 GSM-7 characters in one, 153
// in each of several; a single character outside GSM-7 makes it UCS-2 with 70
// and 67 UTF-16 units. A character of two units is never split. The SMS page
// counts by the same rules.
func segments(text string) int {
	single, part := 160, 153
	width := func(r rune) int {
		if strings.ContainsRune(gsmExtension, r) {
			return 2
		}
		return 1
	}
	for _, r := range text {
		if !strings.ContainsRune(gsmBasic, r) && !strings.ContainsRune(gsmExtension, r) {
			single, part = 70, 67
			width = utf16.RuneLen
			break
		}
	}
	total, parts, used := 0, 1, 0
	for _, r := range text {
		w := width(r)
		total += w
		if used+w > part {
			parts++
			used = 0
		}
		used += w
	}
	if total <= single {
		return 1
	}
	return parts
}
