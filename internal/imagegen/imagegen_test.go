package imagegen_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/imagegen"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// pngBytes is a minimal PNG signature long enough for http.DetectContentType to
// report image/png.
var pngBytes = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R'}

func b64JSONResponse(b []byte, revised string) []byte {
	type item struct {
		B64JSON       string `json:"b64_json"`
		RevisedPrompt string `json:"revised_prompt"`
	}
	out, _ := json.Marshal(map[string]any{"data": []item{{B64JSON: base64.StdEncoding.EncodeToString(b), RevisedPrompt: revised}}})
	return out
}

func TestGenerateGenerationsB64JSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images/generations" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q", ct)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b64JSONResponse(pngBytes, "revised prompt"))
	}))
	defer srv.Close()

	c := imagegen.NewClient(srv.URL, "", "gpt-image-1", nil)
	res, err := c.Generate(context.Background(), model.ImageGenRequest{Prompt: "a cat", Size: "1024x1024"})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if res.MIME != "image/png" {
		t.Fatalf("MIME = %q, want image/png", res.MIME)
	}
	if string(res.Data) != string(pngBytes) {
		t.Fatalf("data mismatch: %x", res.Data)
	}
	if res.RevisedPrompt != "revised prompt" || res.Model != "gpt-image-1" {
		t.Fatalf("metadata = %+v", res)
	}
}

func TestGenerateGenerationsURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/images/generations":
			out, _ := json.Marshal(map[string]any{
				"data": []map[string]any{{"url": "http://" + r.Host + "/image.png"}},
			})
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(out)
		case "/image.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := imagegen.NewClient(srv.URL, "", "", nil)
	res, err := c.Generate(context.Background(), model.ImageGenRequest{Prompt: "a dog"})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if res.MIME != "image/png" || string(res.Data) != string(pngBytes) {
		t.Fatalf("unexpected result: mime=%q data=%x", res.MIME, res.Data)
	}
}

func TestGenerateEditsMultipartContentType(t *testing.T) {
	ref := []byte("REFERENCE-IMAGE-BYTES")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images/edits" {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			t.Errorf("ParseMultipartForm: %v", err)
			return
		}
		file, fh, err := r.FormFile("image")
		if err != nil {
			t.Errorf("FormFile(image): %v", err)
			return
		}
		defer file.Close()
		if ct := fh.Header.Get("Content-Type"); ct != "image/png" {
			t.Errorf("image part Content-Type = %q, want image/png", ct)
		}
		if fh.Filename != "template.png" {
			t.Errorf("image part filename = %q, want template.png", fh.Filename)
		}
		got, _ := io.ReadAll(file)
		if string(got) != string(ref) {
			t.Errorf("image part bytes = %q, want %q", got, ref)
		}
		if v := r.FormValue("model"); v != "gpt-image-1" {
			t.Errorf("model field = %q", v)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b64JSONResponse(pngBytes, ""))
	}))
	defer srv.Close()

	c := imagegen.NewClient(srv.URL, "", "gpt-image-1", nil)
	res, err := c.Generate(context.Background(), model.ImageGenRequest{
		Prompt:         "repaint",
		ReferenceImage: ref,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if res.MIME != "image/png" {
		t.Fatalf("MIME = %q", res.MIME)
	}
}

func TestGenerateEdits404Fallback(t *testing.T) {
	var editsCalled, generationsCalled bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/images/edits":
			editsCalled = true
			http.Error(w, "not implemented", http.StatusNotImplemented)
		case "/images/generations":
			generationsCalled = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(b64JSONResponse(pngBytes, ""))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := imagegen.NewClient(srv.URL, "", "", nil)
	res, err := c.Generate(context.Background(), model.ImageGenRequest{
		Prompt:         "repaint",
		ReferenceImage: []byte("ref"),
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !editsCalled || !generationsCalled {
		t.Fatalf("edits=%v generations=%v; expected fallback to generations", editsCalled, generationsCalled)
	}
	if res.MIME != "image/png" {
		t.Fatalf("MIME = %q", res.MIME)
	}
}

func TestGenerateMissingOpenAIKey(t *testing.T) {
	c := imagegen.NewClient("https://api.openai.com/v1", "", "", nil)
	_, err := c.Generate(context.Background(), model.ImageGenRequest{Prompt: "a cat"})
	if err == nil {
		t.Fatal("expected error for missing OpenAI key")
	}
	if !strings.Contains(err.Error(), "image generation API key is not configured") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestGenerateCustomBaseURLNoKeyAllowed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b64JSONResponse(pngBytes, ""))
	}))
	defer srv.Close()

	// A non-api.openai.com base URL is allowed to run keyless.
	c := imagegen.NewClient(srv.URL, "", "", nil)
	if _, err := c.Generate(context.Background(), model.ImageGenRequest{Prompt: "a cat"}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
}

func TestGenerateUpstreamJSONErrorExtraction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid size parameter"}}`))
	}))
	defer srv.Close()

	apiKey := "sk-secret-1234"
	c := imagegen.NewClient(srv.URL, apiKey, "", nil)
	_, err := c.Generate(context.Background(), model.ImageGenRequest{Prompt: "a cat", APIKey: apiKey})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "invalid size parameter") {
		t.Fatalf("error should surface upstream message, got: %v", err)
	}
	if strings.Contains(err.Error(), apiKey) {
		t.Fatalf("error leaked apiKey: %v", err)
	}
}

func TestListModelsFiltersAndRanksImageModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-live-key" {
			t.Errorf("Authorization = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[
			{"id":"gpt-4o"},
			{"id":"text-embedding-3-small"},
			{"id":"whisper-1"},
			{"id":"dall-e-2"},
			{"id":"dall-e-3"}
		]}`))
	}))
	defer srv.Close()

	c := imagegen.NewClient(srv.URL+"/v1", "", "", nil)
	models, rec, err := c.ListModels(context.Background(), "", "Bearer sk-live-key")
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(models) != 2 || models[0] != "dall-e-3" || models[1] != "dall-e-2" {
		t.Fatalf("models = %v, want [dall-e-3 dall-e-2]", models)
	}
	if rec != "dall-e-3" {
		t.Fatalf("recommended = %q, want dall-e-3", rec)
	}
}

func TestDallE3SkipsEditsEndpointForReferenceImage(t *testing.T) {
	editsCalled := false
	generationsCalled := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/images/edits":
			editsCalled = true
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Invalid model 'dall-e-3' for edits"}}`))
		case "/v1/images/generations":
			generationsCalled = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(b64JSONResponse(pngBytes, ""))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := imagegen.NewClient(srv.URL+"/v1", "sk-test", "dall-e-3", nil)
	res, err := c.Generate(context.Background(), model.ImageGenRequest{
		Prompt:         "goldeneye texture",
		Model:          "dall-e-3",
		ReferenceImage: pngBytes,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if editsCalled || !generationsCalled {
		t.Fatalf("editsCalled=%v generationsCalled=%v; expected dall-e-3 to route directly to generations", editsCalled, generationsCalled)
	}
	if res.Model != "dall-e-3" {
		t.Fatalf("res.Model = %q", res.Model)
	}
}

func TestGenerateEditsInputFidelityHigh(t *testing.T) {
	for _, modelName := range []string{"gpt-image-1", "gpt-image-1.5", "openai/gpt-image-1.5-foo"} {
		var gotFidelity string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/images/edits" {
				http.NotFound(w, r)
				return
			}
			_ = r.ParseMultipartForm(8 << 20)
			gotFidelity = r.FormValue("input_fidelity")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(b64JSONResponse(pngBytes, ""))
		}))
		c := imagegen.NewClient(srv.URL, "", modelName, nil)
		if _, err := c.Generate(context.Background(), model.ImageGenRequest{
			Prompt:         "repaint",
			ReferenceImage: pngBytes,
			InputFidelity:  "high",
		}); err != nil {
			srv.Close()
			t.Fatalf("Generate(%s): %v", modelName, err)
		}
		srv.Close()
		if gotFidelity != "high" {
			t.Fatalf("input_fidelity = %q for model %q, want high", gotFidelity, modelName)
		}
	}
}

func TestGenerateEditsInputFidelityOmittedForMini(t *testing.T) {
	var gotFidelity string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images/edits" {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseMultipartForm(8 << 20)
		gotFidelity = r.FormValue("input_fidelity")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b64JSONResponse(pngBytes, ""))
	}))
	defer srv.Close()

	c := imagegen.NewClient(srv.URL, "", "gpt-image-1-mini", nil)
	if _, err := c.Generate(context.Background(), model.ImageGenRequest{
		Prompt:         "repaint",
		ReferenceImage: pngBytes,
		InputFidelity:  "high",
	}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if gotFidelity != "" {
		t.Fatalf("input_fidelity = %q for gpt-image-1-mini, want empty", gotFidelity)
	}
}

func TestGenerateEditsInputFidelityRetry(t *testing.T) {
	var editsCalls int
	var lastFidelity string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images/edits" {
			http.NotFound(w, r)
			return
		}
		editsCalls++
		_ = r.ParseMultipartForm(8 << 20)
		lastFidelity = r.FormValue("input_fidelity")
		if editsCalls == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Unknown parameter: 'input_fidelity'"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b64JSONResponse(pngBytes, ""))
	}))
	defer srv.Close()

	c := imagegen.NewClient(srv.URL, "", "gpt-image-1", nil)
	res, err := c.Generate(context.Background(), model.ImageGenRequest{
		Prompt:         "repaint",
		ReferenceImage: pngBytes,
		InputFidelity:  "high",
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if editsCalls != 2 {
		t.Fatalf("editsCalls = %d, want 2 (retry without input_fidelity)", editsCalls)
	}
	if lastFidelity != "" {
		t.Fatalf("retry input_fidelity = %q, want empty", lastFidelity)
	}
	if res.MIME != "image/png" {
		t.Fatalf("MIME = %q", res.MIME)
	}
}
