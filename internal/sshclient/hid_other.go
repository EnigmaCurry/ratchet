//go:build !linux

package sshclient

// Non-Linux stub: native /dev/hidraw* CTAP HID access is Linux-only. The unlock
// cascade falls back to fido2-assert and/or the browser on these platforms.

// EnumerateHIDDevices always returns no devices on non-Linux platforms.
func EnumerateHIDDevices() ([]HIDDevice, error) {
	return nil, nil
}
