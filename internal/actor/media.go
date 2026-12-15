package actor

import (
	"context"
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

const maxVisionImagesPerPrompt = 4

// maxViewImageBytes caps a single view_image payload at 10 MiB.
const maxViewImageBytes = 10 << 20

// viewedWorkspaceImage is one workspace image loaded into multimodal vision
// input during a turn via the view_image tool.
type viewedWorkspaceImage struct {
	Path    string
	MIME    string
	Size    int
	DataURL string
}

var podMediaURLPattern = regexp.MustCompile(`/api/pods/([a-zA-Z0-9_-]+)/media/([a-zA-Z0-9._-]+)`)

type podMediaFile struct {
	Filename string
	Data     []byte
}

func (e *Engine) mediaBaseDir() string {
	if e.deps.Cfg.DataDir != "" {
		return e.deps.Cfg.DataDir
	}
	return os.TempDir()
}

func visionMIME(filename string) string {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	default:
		return ""
	}
}

// detectVisionMIME returns the raster-image MIME type for a file, preferring
// its extension and falling back to content sniffing when the extension is
// unrecognized. Returns "" for anything that is not a supported raster image.
func detectVisionMIME(path string, raw []byte) string {
	if m := visionMIME(path); m != "" {
		return m
	}
	if len(raw) > 0 {
		switch ct := http.DetectContentType(raw); ct {
		case "image/png", "image/jpeg", "image/gif", "image/webp":
			return ct
		}
	}
	return ""
}

// enrichMessagesWithPodMedia inspects user ChatMessages (newest first) for
// Pod-scoped /api/pods/<podID>/media/<filename> references, attaches up to
// maxVisionImagesPerPrompt base64 data URLs to ChatMessage.ImageURLs so
// multimodal vision models see drawings/screenshots directly, and collects the
// raw files so sandbox tools can lazily sync /workspace/uploads/<filename> even
// if the Pod container was reaped when the user uploaded the image.
func (e *Engine) enrichMessagesWithPodMedia(pod model.Pod, msgs []model.ChatMessage) ([]model.ChatMessage, []podMediaFile) {
	if len(msgs) == 0 || pod.ID == "" {
		return msgs, nil
	}
	baseDir := e.mediaBaseDir()
	seenFiles := make(map[string]bool)
	var files []podMediaFile
	visionBudget := maxVisionImagesPerPrompt

	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "user" || !strings.Contains(msgs[i].Content, "/api/pods/") {
			continue
		}
		matches := podMediaURLPattern.FindAllStringSubmatch(msgs[i].Content, -1)
		if len(matches) == 0 {
			continue
		}
		var msgImages []string
		seenInMsg := make(map[string]bool)
		for _, m := range matches {
			refPodID, filename := m[1], m[2]
			if refPodID != pod.ID || filename == "" || strings.Contains(filename, "..") || seenInMsg[filename] {
				continue
			}
			seenInMsg[filename] = true
			raw, err := os.ReadFile(filepath.Join(baseDir, "media", pod.ID, filename))
			if err != nil || len(raw) == 0 {
				continue
			}
			if pod.Encrypted || vault.IsEncryptedPodBytes(raw) {
				if e.deps.PeekPodDEK == nil {
					continue
				}
				dek, ok := e.deps.PeekPodDEK(pod.ID)
				if !ok || len(dek) != 32 {
					vault.ZeroBytes(dek)
					continue
				}
				dec, derr := vault.OpenPodBytes(dek, pod.ID, "media:"+filename, raw)
				vault.ZeroBytes(dek)
				if derr != nil || len(dec) == 0 {
					continue
				}
				raw = dec
			}
			if !seenFiles[filename] {
				seenFiles[filename] = true
				files = append(files, podMediaFile{Filename: filename, Data: raw})
			}
			if mime := visionMIME(filename); mime != "" && visionBudget > 0 {
				visionBudget--
				dataURL := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(raw)
				msgImages = append(msgImages, dataURL)
			}
		}
		if len(msgImages) > 0 {
			msgs[i].ImageURLs = msgImages
		}
	}
	return msgs, files
}

// syncPodMediaToSandbox ensures every media file referenced in the active turn
// is present under /workspace/uploads/ inside the Pod container before a
// sandbox tool (bash / read_file) executes.
func (e *Engine) syncPodMediaToSandbox(ctx context.Context, pod model.Pod, bot model.Bot, files []podMediaFile) {
	if len(files) == 0 || e.deps.Sandbox == nil {
		return
	}
	booted := false
	var synced []string
	for _, f := range files {
		dest := "/workspace/uploads/" + f.Filename
		active, err := e.deps.Sandbox.WriteFileBytesIfActive(ctx, pod, dest, f.Data)
		if err == nil && active {
			synced = append(synced, dest)
			continue
		}
		if !booted {
			booted = true
			_, _ = e.deps.Sandbox.RunBash(ctx, model.BashRequest{
				Pod:         pod,
				BotID:       bot.ID,
				BotName:     bot.Name,
				Command:     "mkdir -p /workspace/uploads",
				WaitSeconds: 30,
			})
			if active, err := e.deps.Sandbox.WriteFileBytesIfActive(ctx, pod, dest, f.Data); err == nil && active {
				synced = append(synced, dest)
			}
		}
	}
	if len(synced) > 0 {
		e.publishWorkspaceChanged(pod, bot.ID, synced, "media_sync")
	}
}
