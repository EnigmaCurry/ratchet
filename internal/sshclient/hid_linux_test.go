//go:build linux

package sshclient

import "testing"

// A minimal CTAP HID report descriptor: Usage Page (FIDO 0xF1D0), Usage (0x01),
// Collection (Application), a 64-byte input report and a 64-byte output report.
func fidoDescriptor() []byte {
	return []byte{
		0x06, 0xD0, 0xF1, // Usage Page (F1D0)
		0x09, 0x01, // Usage (01)
		0xA1, 0x01, // Collection (Application)
		0x09, 0x20, // Usage (20) - data in
		0x15, 0x00, // Logical Min (0)
		0x26, 0xFF, 0x00, // Logical Max (255)
		0x75, 0x08, // Report Size (8)
		0x95, 0x40, // Report Count (64)
		0x81, 0x02, // Input (Data, Var, Abs)
		0x09, 0x21, // Usage (21) - data out
		0x15, 0x00,
		0x26, 0xFF, 0x00,
		0x75, 0x08,
		0x95, 0x40,
		0x91, 0x02, // Output (Data, Var, Abs)
		0xC0, // End Collection
	}
}

func TestHIDDescriptorHasFIDOUsage(t *testing.T) {
	if !hidDescriptorHasFIDOUsage(fidoDescriptor()) {
		t.Fatal("expected FIDO CTAP HID descriptor to be detected")
	}
}

func TestHIDDescriptorRejectsOtherUsage(t *testing.T) {
	// Usage Page 0x0001 (Generic Desktop), Usage 0x06 (Keyboard).
	desc := []byte{
		0x05, 0x01, // Usage Page (Generic Desktop)
		0x09, 0x06, // Usage (Keyboard)
		0xA1, 0x01, // Collection
		0xC0,
	}
	if hidDescriptorHasFIDOUsage(desc) {
		t.Fatal("keyboard descriptor should not be detected as FIDO")
	}
}
