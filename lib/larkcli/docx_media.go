package larkcli

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var stagedImageName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,95}\.[A-Za-z]{3,4}$`)
var windowsDeviceName = regexp.MustCompile(`(?i)^(?:aux|con|nul|prn|com[0-9]|lpt[0-9])$`)

// CreateWithMedia stages the image files referenced by the XML as @./name.
// One CLI request owns the create, upload and bind steps.
func (d *Docx) CreateWithMedia(ctx context.Context, parent, title string, body []byte, tempDir string, media map[string][]byte) (Document, error) {
	dir, err := stageDocImages(ctx, tempDir, body, media)
	if err != nil {
		return Document{}, err
	}
	if dir != "" {
		defer os.RemoveAll(dir)
	}
	return d.create(ctx, parent, title, body, dir)
}

// ApplyWithMedia writes positioned images in one XML mutation. Body overwrite
// accepts existing media tokens in addition to staged local images.
func (d *Docx) ApplyWithMedia(ctx context.Context, token, revision string, op DocMutation, tempDir string, media map[string][]byte) (ApplyResult, error) {
	overwriteXML := op.Kind == "overwrite"
	if !overwriteXML && op.Kind != "block_replace" && op.Kind != "block_insert_after" {
		return ApplyResult{}, errors.Join(ErrNotDispatched, ErrUnsupportedCapability)
	}
	dir, err := stageDocImages(ctx, tempDir, []byte(op.XML), media)
	if err != nil {
		return ApplyResult{}, err
	}
	if dir != "" {
		defer os.RemoveAll(dir)
	}
	return d.apply(ctx, token, revision, op, dir, overwriteXML)
}

func documentMutationTimeout(dir string) time.Duration {
	if dir != "" {
		return transferTimeout
	}
	return businessTimeout
}

func stageDocImages(ctx context.Context, tempDir string, body []byte, media map[string][]byte) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", errors.Join(ErrNotDispatched, err)
	}
	if !validateStagedDocImages(body, media) {
		return "", errors.Join(ErrNotDispatched, ErrProtocol)
	}
	if len(media) == 0 {
		return "", nil
	}
	dir, err := os.MkdirTemp(tempDir, "drivebridge-doc-images-")
	if err != nil {
		return "", errors.Join(ErrNotDispatched, mediaFileError(err))
	}
	staged := false
	defer func() {
		if !staged {
			_ = os.RemoveAll(dir)
		}
	}()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", errors.Join(ErrNotDispatched, mediaFileError(err))
	}
	defer root.Close()
	for name, data := range media {
		if err := ctx.Err(); err != nil {
			return "", errors.Join(ErrNotDispatched, err)
		}
		file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return "", errors.Join(ErrNotDispatched, mediaFileError(err))
		}
		_, writeErr := file.Write(data)
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return "", errors.Join(ErrNotDispatched, mediaFileError(err))
		}
	}
	staged = true
	return dir, nil
}

func validateStagedDocImages(body []byte, media map[string][]byte) bool {
	seenNames := make(map[string]bool, len(media))
	for name, data := range media {
		ext := filepath.Ext(name)
		mime := docMediaExtensionMIME[strings.ToLower(ext)]
		folded := strings.ToLower(name)
		if !stagedImageName.MatchString(name) || windowsDeviceName.MatchString(strings.TrimSuffix(name, ext)) || seenNames[folded] ||
			len(data) == 0 || int64(len(data)) > maxDocMediaSize || mime == "" || mime == "image/x-icon" || http.DetectContentType(data) != mime {
			return false
		}
		seenNames[folded] = true
	}
	references := make(map[string]bool, len(media))
	var foundImage bool
	dec := xml.NewDecoder(bytes.NewReader(body))
	for {
		start := dec.InputOffset()
		token, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return foundImage && len(references) == len(media)
		}
		if err != nil {
			return false
		}
		raw := body[start:dec.InputOffset()]
		switch value := token.(type) {
		case xml.CharData:
			// The CLI also recognizes inline Markdown image destinations in XML.
			if !bytes.HasPrefix(raw, []byte("<![CDATA[")) && bytes.Contains(raw, []byte("![")) {
				return false
			}
		case xml.StartElement:
			if bytes.Contains(raw, []byte("![")) || !validateStagedImageTag(value, media, references) {
				return false
			}
			foundImage = foundImage || value.Name.Local == "img"
		case xml.Directive, xml.ProcInst:
			return false
		}
	}
}

func validateStagedImageTag(tag xml.StartElement, media map[string][]byte, references map[string]bool) bool {
	if tag.Name.Local != "img" && tag.Name.Local != "source" {
		return true
	}
	if tag.Name.Space != "" {
		return false
	}
	var path, src string
	var competing bool
	for _, attr := range tag.Attr {
		switch attr.Name.Local {
		case "path":
			if tag.Name.Local != "img" || attr.Name.Space != "" || path != "" || !strings.HasPrefix(attr.Value, "@./") {
				return false
			}
			path = attr.Value
		case "src":
			if attr.Name.Space != "" || src != "" || attr.Value == "" {
				return false
			}
			src = attr.Value
		case "href":
			if tag.Name.Local == "img" {
				return false
			}
		case "token", "img_key", "img-key", "url":
			competing = true
		}
	}
	if path == "" {
		return tag.Name.Local == "source" || !competing && docMediaToken.MatchString(src)
	}
	name := strings.TrimPrefix(path, "@./")
	if _, ok := media[name]; competing || src != "" || !ok {
		return false
	}
	references[name] = true
	return true
}
