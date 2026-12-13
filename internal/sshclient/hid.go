package sshclient

// HIDDevice is the minimal 64-byte HID report transport required by the CTAPHID
// framing layer. Implementations live in hid_linux.go (Linux /dev/hidraw*, with
// the leading report-ID byte handled internally) and hid_other.go (a stub on
// non-Linux). Tests substitute an in-memory fake device.
//
// All packets are exactly CTAPHIDPacketSize bytes and carry no report-ID byte:
// the Linux implementation prepends/strips the 0x00 report ID at the /dev/hidraw
// boundary (writes are 65 bytes, reads are 64 bytes).
type HIDDevice interface {
	// Write sends one 64-byte CTAPHID packet to the device.
	Write(pkt []byte) error
	// Read blocks until one 64-byte CTAPHID packet is available and copies it
	// into pkt (which must be at least 64 bytes long).
	Read(pkt []byte) error
	// Close releases the device. It must unblock any in-flight Read.
	Close() error
	// Path returns a human-readable device path for diagnostics.
	Path() string
}

// ErrNoHIDDevices is returned by the native unlock path when no FIDO CTAP HID
// device is found.
type ErrNoHIDDevices struct{}

func (ErrNoHIDDevices) Error() string {
	return "no FIDO2 CTAP HID devices found"
}
