//go:build linux

package sshclient

// Native Linux FIDO2 CTAP HID discovery over /dev/hidraw* (zero CGO).
//
// Discovery scans /sys/class/hidraw/hidraw*/device/report_descriptor and parses
// the HID report descriptor looking for usage page 0xF1D0 (FIDO Alliance) with
// usage 0x01 (CTAP HID). The device is opened O_RDWR. Writes prepend the 0x00
// report-ID byte (65 bytes on the wire); reads return 64 bytes directly, since
// FIDO CTAP devices use no numbered report ID.

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
)

const (
	fidoUsagePage = 0xF1D0
	ctapHIDUsage  = 0x01
)

// EnumerateHIDDevices returns all FIDO CTAP HID devices currently attached.
func EnumerateHIDDevices() ([]HIDDevice, error) {
	entries, err := filepath.Glob("/sys/class/hidraw/hidraw*")
	if err != nil {
		return nil, err
	}
	sort.Strings(entries)

	var devices []HIDDevice
	for _, sysPath := range entries {
		devNode := filepath.Base(sysPath)
		reportDesc, err := os.ReadFile(filepath.Join(sysPath, "device", "report_descriptor"))
		if err != nil {
			// Device may have been unplugged between glob and read; skip.
			continue
		}
		if !hidDescriptorHasFIDOUsage(reportDesc) {
			continue
		}
		dev, err := openHIDRaw("/dev/" + devNode)
		if err != nil {
			continue
		}
		devices = append(devices, dev)
	}
	return devices, nil
}

// openHIDRaw opens a /dev/hidrawN node O_RDWR.
func openHIDRaw(path string) (HIDDevice, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	return &hidrawDevice{f: f, path: path}, nil
}

type hidrawDevice struct {
	f    *os.File
	path string
}

func (d *hidrawDevice) Write(pkt []byte) error {
	if len(pkt) != 64 {
		return fmt.Errorf("hidraw: write packet must be 64 bytes, got %d", len(pkt))
	}
	// Prepend the 0x00 report-ID byte expected by the Linux HID subsystem.
	buf := make([]byte, 65)
	buf[0] = 0x00
	copy(buf[1:], pkt)
	_, err := d.f.Write(buf)
	return err
}

func (d *hidrawDevice) Read(pkt []byte) error {
	if len(pkt) < 64 {
		return fmt.Errorf("hidraw: read buffer must be at least 64 bytes, got %d", len(pkt))
	}
	_, err := io.ReadFull(d.f, pkt[:64])
	return err
}

func (d *hidrawDevice) Close() error {
	return d.f.Close()
}

func (d *hidrawDevice) Path() string { return d.path }

// hidDescriptorHasFIDOUsage parses a HID report descriptor and reports whether
// it declares usage page 0xF1D0 with usage 0x01 (CTAP HID).
func hidDescriptorHasFIDOUsage(desc []byte) bool {
	var usagePage uint32
	var usages []uint32 // local usages, reset at each Main item

	i := 0
	for i < len(desc) {
		b := desc[i]
		i++
		// Short item header: bTag (bits 7-4), bType (bits 3-2), bSize (bits 1-0).
		bType := (b >> 2) & 0x03
		bTag := b >> 4

		if bType == 0x03 { // long item
			if i >= len(desc) {
				break
			}
			dataLen := int(desc[i])
			i++
			if i+dataLen > len(desc) {
				break
			}
			i += dataLen
			continue
		}

		bSize := b & 0x03
		dataBytes := [...]int{0, 1, 2, 4}[bSize]

		var val uint32
		for j := 0; j < dataBytes; j++ {
			if i >= len(desc) {
				return false
			}
			val |= uint32(desc[i]) << (8 * uint(j))
			i++
		}

		switch bType {
		case 0: // Main
			switch bTag {
			case 0x8, 0x9, 0xA, 0xB: // Input, Output, Collection, Feature
				if usagePage == fidoUsagePage {
					for _, u := range usages {
						if u == ctapHIDUsage {
							return true
						}
					}
				}
				usages = usages[:0]
			}
		case 1: // Global
			if bTag == 0x0 {
				usagePage = val // Usage Page
			}
		case 2: // Local
			if bTag == 0x0 {
				usages = append(usages, val) // Usage
			}
		}
	}
	return false
}
