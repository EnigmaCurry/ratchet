package model

// PushDeviceChange names the settings of a paired device that a request changes, like
// PodChange those of a Pod: by a pointer to each new value; nil leaves what is stored. An
// endpoint, key or secret among them makes the device active again, without an error.
type PushDeviceChange struct {
	Label      *string
	Endpoint   *string
	P256DH     *string
	AuthSecret *string
}
