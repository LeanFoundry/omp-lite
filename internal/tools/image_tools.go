package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
	"omp-lite/internal/imgtools"
)

// ImageDeps wires the native image tools to the session configuration,
// credential resolver and HTTP transport. Config is informational; KeyFor
// owns credential precedence and must not leak secrets in errors.
type ImageDeps struct {
	Config     *config.Config
	KeyFor     func(ctx context.Context, provider string) (string, error)
	HTTPClient *http.Client
}

// RegisterImages registers one <name>_generate_image tool per images.<name>
// block. They spend quota and may write files, so they are write-tier tools.
// Without a block, generate_image answers with the setup steps.
func RegisterImages(r *Registry, deps ImageDeps) error {
	if r == nil {
		return errors.New("tools: nil registry")
	}
	if deps.Config == nil {
		return nil
	}
	if len(deps.Config.Images.Backends) == 0 {
		return r.Register(needsSetup(agent.Tool{
			Name:        "generate_image",
			Label:       "Image",
			Description: "Generate or edit an image. Use only when the user requests image generation or editing.",
			Schema:      imageSchema,
		}, "images", "images:\n  <name of a provider in models.yml>:\n    model: <its image model>"))
	}
	for _, name := range slices.Sorted(maps.Keys(deps.Config.Images.Backends)) {
		backend := deps.Config.ImageBackend(name)
		client := imgtools.New(imgtools.Deps{KeyFor: deps.KeyFor, HTTPClient: deps.HTTPClient})
		client.BaseURL = backend.BaseURL
		if err := r.Register(newImageTool(client, name, backend)); err != nil {
			return err
		}
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

const imageSchema = `{
  "type": "object",
  "properties": {
    "prompt": {"type": "string", "minLength": 1, "description": "What to generate or how to edit the input image."},
    "image": {"type": "string", "minLength": 1, "description": "Local PNG, JPEG or WebP path for an edit; omit for a new generation."},
    "size": {"type": "string", "minLength": 1, "description": "WIDTHxHEIGHT, e.g. 1024x1024, or auto; omit for the model default."},
    "model": {"type": "string", "minLength": 1, "description": "Image model of this gateway; omit for the configured one."},
    "num_inference_steps": {"type": "integer", "minimum": 1, "description": "Diffusion steps, for models that take them; omit for the server default."},
    "true_cfg_scale": {"type": "number", "minimum": 0, "description": "CFG scale, for models that take it; omit for the server default."},
    "seed": {"type": "integer", "minimum": -1, "description": "Random seed, or -1 for random, for models that take it."},
    "save": {"type": "string", "enum": ["none", "project", "global", "custom"], "description": "Where to save: project (default, .omp/generated-images/<session>/), global (~/.omp/agent/generated-images/<session>/), custom (requires saveDir) or none."},
    "saveDir": {"type": "string", "minLength": 1, "description": "Directory for save=custom: absolute or relative to the working directory."}
  },
  "required": ["prompt"],
  "additionalProperties": false
}`

var imageSizeExp = regexp.MustCompile(`^([1-9][0-9]*x[1-9][0-9]*|auto)$`)

type imageOutput struct {
	Provider  string                `json:"provider"`
	Model     string                `json:"model"`
	Operation string                `json:"operation"`
	SaveMode  string                `json:"saveMode"`
	Images    []imgtools.SavedImage `json:"images"`
	Usage     json.RawMessage       `json:"usage,omitempty"`
	Note      string                `json:"note,omitempty"`
}

type imageTool struct {
	client  *imgtools.Client
	backend string
	config  config.ImageBackendConfig
}

func newImageTool(client *imgtools.Client, backend string, cfg config.ImageBackendConfig) *imageTool {
	return &imageTool{client: client, backend: backend, config: cfg}
}

func (h *imageTool) name() string { return h.backend + "_generate_image" }

func (h *imageTool) Tool() agent.Tool {
	model := h.config.Model
	if model == "" {
		model = "the model you name"
	}
	return agent.Tool{
		Name:  h.name(),
		Label: "Image (" + h.backend + ")",
		Description: "Generate or edit an image on the " + h.backend + " gateway with " + model + ". " +
			"Use only when the user requests image generation or editing; consumes API quota. " +
			"Supply a local PNG, JPEG or WebP path as image for an edit. " +
			"Returns image metadata and saved paths; save defaults to project storage under " +
			".omp/generated-images/<session>/. Calls time out after five minutes and are never retried, " +
			"to avoid duplicate billed work.",
		Schema:   imageSchema,
		Approval: "write",
	}
}

type imageArgs struct {
	Prompt            string   `json:"prompt"`
	Image             string   `json:"image"`
	Size              string   `json:"size"`
	Model             string   `json:"model"`
	NumInferenceSteps *int     `json:"num_inference_steps"`
	TrueCFGScale      *float64 `json:"true_cfg_scale"`
	Seed              *int64   `json:"seed"`
	Save              string   `json:"save"`
	SaveDir           string   `json:"saveDir"`
}

func (h *imageTool) Execute(ctx context.Context, raw json.RawMessage, tc *Context) (agent.ToolResult, error) {
	var args imageArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return h.fail("invalid arguments: %v", err), nil
	}
	prompt := strings.TrimSpace(args.Prompt)
	if prompt == "" {
		return h.fail("prompt is required"), nil
	}
	size := strings.TrimSpace(args.Size)
	if size != "" && !imageSizeExp.MatchString(size) {
		return h.fail("size must be WIDTHxHEIGHT, e.g. 1024x1024, or auto"), nil
	}
	if args.NumInferenceSteps != nil && *args.NumInferenceSteps < 1 {
		return h.fail("num_inference_steps must be at least 1"), nil
	}
	if args.TrueCFGScale != nil && *args.TrueCFGScale < 0 {
		return h.fail("true_cfg_scale must not be negative"), nil
	}
	if args.Seed != nil && *args.Seed < -1 {
		return h.fail("seed must be -1 or greater"), nil
	}
	mode, dir, err := prepareSave(args.Save, args.SaveDir, tc)
	if err != nil {
		return h.fail("%v", err), nil
	}
	params := imgtools.Params{
		Provider:           h.backend,
		CredentialProvider: h.config.CredentialProvider,
		Prompt:             prompt,
		Model:              firstNonEmpty(strings.TrimSpace(args.Model), h.config.Model),
		Size:               size,
		NumInferenceSteps:  args.NumInferenceSteps,
		TrueCFGScale:       args.TrueCFGScale,
		Seed:               args.Seed,
	}
	if strings.TrimSpace(args.Image) != "" {
		path, resolveErr := resolvePath(tc, args.Image)
		if resolveErr != nil {
			return h.fail("edit input: %v", resolveErr), nil
		}
		data, format, loadErr := imgtools.LoadEditImage(path)
		if loadErr != nil {
			return h.fail("%v", loadErr), nil
		}
		params.ImageData = data
		params.ImageName = path
		params.ImageFormat = format
	}
	result, err := h.client.Call(ctx, params)
	if err != nil {
		return h.fail("%v", err), nil
	}
	return imageResult(result, mode, dir), nil
}

func (h *imageTool) fail(format string, args ...any) agent.ToolResult {
	return imageFailure("%s: "+format, append([]any{h.name()}, args...)...)
}

// prepareSave validates the mode and resolves the destination before any
// billed request runs, so an invalid custom directory costs nothing.
func prepareSave(rawMode, rawDir string, tc *Context) (imgtools.SaveMode, string, error) {
	mode := imgtools.SaveMode(strings.TrimSpace(rawMode))
	if mode == "" {
		mode = imgtools.SaveProject
	}
	switch mode {
	case imgtools.SaveNone, imgtools.SaveProject, imgtools.SaveGlobal, imgtools.SaveCustom:
	default:
		return "", "", fmt.Errorf("save must be none, project, global or custom")
	}
	if tc == nil {
		tc = &Context{}
	}
	dir, err := imgtools.ResolveDir(imgtools.SaveOptions{
		Mode:      mode,
		SaveDir:   rawDir,
		Cwd:       tc.Cwd,
		SessionID: tc.SessionID,
	})
	if err != nil {
		return "", "", err
	}
	return mode, dir, nil
}

// imageResult saves the decoded bytes and returns metadata only: base64 never
// enters the transcript. save=none yields a bounded note instead.
func imageResult(result *imgtools.Result, mode imgtools.SaveMode, dir string) agent.ToolResult {
	out := imageOutput{
		Provider:  result.Provider,
		Model:     result.Model,
		Operation: result.Operation,
		SaveMode:  string(mode),
		Images:    imgtools.SaveImages(result.Images, dir),
		Usage:     result.Usage,
	}
	if mode == imgtools.SaveNone {
		out.Note = noSaveNote(result.Images)
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return imageFailure("image generated, but metadata could not be encoded: %v", err)
	}
	return agent.ToolResult{Content: string(encoded)}
}

func noSaveNote(images []imgtools.DecodedImage) string {
	note := fmt.Sprintf("save=none: %d image(s) not written and not embedded in the transcript", len(images))
	for i, img := range images {
		if i >= 3 {
			break
		}
		note += fmt.Sprintf("; %dx%d %s %d bytes", img.Width, img.Height, img.Format, len(img.Data))
	}
	if len(note) > 400 {
		note = note[:400] + "…"
	}
	return note
}

func imageFailure(format string, args ...any) agent.ToolResult {
	return agent.ToolResult{Content: fmt.Sprintf(format, args...), IsError: true}
}
