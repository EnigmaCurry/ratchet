package matrix

import (
	"bytes"
	"context"
	_ "embed"
	"image"
	"image/color"
	"image/draw"
	"image/png"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Bot avatars are drawn in the browser, so the server has no picture of them.
// Ghosts get the Ratchet icon on a background color that tells styles apart.
//
//go:embed icon.png
var iconPNG []byte

var avatarColors = map[string]color.RGBA{
	model.AvatarHeadRatchet:      {0x1f, 0x6f, 0x43, 0xff},
	model.AvatarHeadCyber:        {0x7a, 0x2f, 0xa8, 0xff},
	model.AvatarHeadGoldeneye:    {0xa6, 0x7c, 0x1a, 0xff},
	model.AvatarHeadPaddle:       {0x9a, 0x4a, 0x1f, 0xff},
	model.AvatarHeadOscilloscope: {0x1a, 0x7f, 0x86, 0xff},
	model.AvatarHeadCRT:          {0x2b, 0x5f, 0xa8, 0xff},
	model.AvatarHeadEcho:         {0x4a, 0x4f, 0xb5, 0xff},
	model.AvatarHeadNixie:        {0xb5, 0x4a, 0x2a, 0xff},
	model.AvatarHeadTrace:        {0x5a, 0x7a, 0x1f, 0xff},
	model.AvatarHeadAxiom:        {0x8f, 0x2a, 0x4f, 0xff},
}

func avatarStyle(bot model.Bot) string {
	if _, ok := avatarColors[bot.AvatarHead]; ok {
		return bot.AvatarHead
	}
	return model.AvatarHeadRatchet
}

func avatarPNG(style string) ([]byte, error) {
	icon, err := png.Decode(bytes.NewReader(iconPNG))
	if err != nil {
		return nil, err
	}
	const size, border = 256, 32
	out := image.NewRGBA(image.Rect(0, 0, size, size))
	draw.Draw(out, out.Bounds(), image.NewUniform(avatarColors[style]), image.Point{}, draw.Src)
	draw.Draw(out, image.Rect(border, border, size-border, size-border), icon, icon.Bounds().Min, draw.Over)
	var buf bytes.Buffer
	err = png.Encode(&buf, out)
	return buf.Bytes(), err
}

// uploadAvatar returns the mxc:// URI of a style's picture, uploading it once
// per process.
func (b *Bridge) uploadAvatar(ctx context.Context, style string) (string, error) {
	b.mu.Lock()
	uri := b.avatars[style]
	b.mu.Unlock()
	if uri != "" {
		return uri, nil
	}
	data, err := avatarPNG(style)
	if err != nil {
		return "", err
	}
	if uri, err = b.client.Upload(ctx, b.botID(), "ratchet-"+style+".png", "image/png", data); err != nil {
		return "", err
	}
	b.mu.Lock()
	b.avatars[style] = uri
	b.mu.Unlock()
	return uri, nil
}
