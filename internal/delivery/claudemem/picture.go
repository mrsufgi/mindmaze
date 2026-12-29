package claudemem

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"uuid"

	"go.uber.org/zap"
	"golang.org/x/image/webp"

	"github.com/mrsufgi/mindmaze/internal/domain/memory"
	"github.com/mrsufgi/mindmaze/internal/gateway/postgres"
)

const (
	// The client sends pictures of at most 3 MB, and a few fields beside them.
	maxUploadBytes = 3<<20 + 64<<10
	// maxPictureBytes is the most the client takes as the small copy of a picture. The server makes no copies: it passes
	// the picture itself on as the small one too.
	maxPictureBytes = 256 << 10

	pictureType = "image/webp"
)

// upload is what the client sends beside a picture. The rest of it says where on the member's machine it came from, and
// is not kept.
type upload struct {
	ID         string `json:"id"`
	Encoder    string `json:"encoder"`
	Provenance struct {
		Recipe string `json:"recipe"`
	} `json:"provenance"`
	Canonical struct {
		SHA256 string `json:"sha256"`
		Width  int    `json:"width"`
		Height int    `json:"height"`
	} `json:"canonical"`
}

// The client refuses an answer with anything else in these two, and then sends the picture again for ever.
var (
	encoderName = regexp.MustCompile(`^sharp-[0-9.]{1,30}/vips-[0-9.]{1,30}$`)
	recipes     = []string{"screenshot-v1", "photo-v1"}
)

type pictureCopy struct {
	SHA256   string `json:"sha256"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	Bytes    int    `json:"byteLength"`
	MimeType string `json:"mimeType"`
}

type pictureInfo struct {
	ID      string      `json:"id"`
	State   string      `json:"state"`
	Recipe  string      `json:"recipe"`
	Encoder string      `json:"encoder"`
	Viewer  pictureCopy `json:"viewer"`
	Small   pictureCopy `json:"llm"`
}

func toInfo(picture *memory.Picture) pictureInfo {
	whole := pictureCopy{SHA256: checksum(picture.WebP), Width: picture.Width, Height: picture.Height, Bytes: len(picture.WebP), MimeType: pictureType}
	return pictureInfo{ID: picture.ID, State: "ready", Recipe: picture.Recipe, Encoder: picture.Encoder, Viewer: whole, Small: whole}
}

func checksum(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// signedIn returns the member of a token. The client does not name the member when it sends or reads pictures.
func (s *Server) signedIn(r *http.Request) (memory.Member, error) {
	token := bearer(r)
	if token == "" {
		return memory.Member{}, memory.ErrUnauthorized
	}
	return inTeam(s.store.Authenticate(r.Context(), "", token))
}

// inTeam refuses whoever left: they have a token and nothing to read or send.
func inTeam(member memory.Member, err error) (memory.Member, error) {
	if err == nil && len(member.Teams) == 0 {
		err = memory.ErrUnauthorized
	}
	return member, err
}

func (s *Server) savePicture(r *http.Request) (any, error) {
	member, err := s.signedIn(r)
	if err != nil {
		return nil, err
	}
	picture, err := readUpload(r)
	if err != nil {
		return nil, err
	}
	picture.OwnerID = member.ID
	if err = s.store.SavePicture(r.Context(), &picture); errors.Is(err, memory.ErrNotFound) {
		return nil, refuse(http.StatusConflict, "checksum_mismatch")
	} else if err != nil {
		return nil, err
	}
	return toInfo(&picture), nil
}

// readParts reads a form into memory: the server may write no files.
func readParts(r *http.Request) (map[string][]byte, error) {
	r.Body = http.MaxBytesReader(nil, r.Body, maxUploadBytes)
	form, err := r.MultipartReader()
	if err != nil {
		return nil, err
	}
	parts := map[string][]byte{}
	for {
		part, partErr := form.NextPart()
		if errors.Is(partErr, io.EOF) {
			return parts, nil
		}
		if partErr != nil {
			return nil, partErr
		}
		if parts[part.FormName()], err = io.ReadAll(part); err != nil {
			return nil, err
		}
	}
}

func readUpload(r *http.Request) (memory.Picture, error) {
	invalid := refuse(http.StatusBadRequest, "invalid_manifest")
	parts, err := readParts(r)
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return memory.Picture{}, refuse(http.StatusRequestEntityTooLarge, "upload_body_too_large")
	}
	if err != nil {
		return memory.Picture{}, invalid
	}
	sent, err := decode[upload](parts["manifest"])
	if err != nil || !encoderName.MatchString(sent.Encoder) || !slices.Contains(recipes, sent.Provenance.Recipe) {
		return memory.Picture{}, invalid
	}
	if id, parseErr := uuid.Parse(sent.ID); parseErr != nil || id.String() != sent.ID {
		return memory.Picture{}, invalid
	}
	content := parts["canonical"]
	// The browser of a teammate shows these bytes, so they must be a picture whoever sent them.
	size, err := webp.DecodeConfig(bytes.NewReader(content))
	switch {
	case err != nil:
		return memory.Picture{}, refuse(http.StatusUnsupportedMediaType, "unsupported_format")
	case checksum(content) != sent.Canonical.SHA256:
		return memory.Picture{}, refuse(http.StatusUnprocessableEntity, "checksum_mismatch")
	case size.Width != sent.Canonical.Width || size.Height != sent.Canonical.Height:
		return memory.Picture{}, invalid
	case len(content) > maxPictureBytes:
		return memory.Picture{}, refuse(http.StatusRequestEntityTooLarge, "derivative_too_large")
	}
	return memory.Picture{
		ID: sent.ID, Recipe: sent.Provenance.Recipe, Encoder: sent.Encoder, Width: size.Width, Height: size.Height, WebP: content,
	}, nil
}

// ownPicture finds a picture for the member who sent it, on any of their devices.
func (s *Server) ownPicture(r *http.Request) (memory.Picture, error) {
	member, err := s.signedIn(r)
	if err != nil {
		return memory.Picture{}, err
	}
	return s.store.Picture(r.Context(), member.ID, nil, r.PathValue("id"))
}

func (s *Server) describePicture(r *http.Request) (any, error) {
	picture, err := s.ownPicture(r)
	if err != nil {
		return nil, noPicture(err)
	}
	return toInfo(&picture), nil
}

func (s *Server) ownPictureCopy(r *http.Request) (memory.Picture, error) {
	if variant := r.PathValue("variant"); variant != "viewer" && variant != "llm" {
		return memory.Picture{}, memory.ErrNotFound
	}
	return s.ownPicture(r)
}

func (s *Server) deletePicture(r *http.Request) (any, error) {
	member, err := s.signedIn(r)
	if err != nil {
		return nil, err
	}
	if err = s.store.DeletePicture(r.Context(), member.ID, r.PathValue("id")); err != nil {
		return nil, noPicture(err)
	}
	return map[string]bool{"ok": true}, nil
}

// noPicture uses the client's own code for a picture that is not there. It takes any other for a broken one.
func noPicture(err error) error {
	if errors.Is(err, memory.ErrNotFound) {
		return refuse(http.StatusNotFound, "media_not_found")
	}
	return err
}

// teamPicture finds a picture for whoever opened its link: a person the proxy signed in, or a program with a token.
func (s *Server) teamPicture(r *http.Request) (memory.Picture, error) {
	member, err := s.signedIn(r)
	if login := s.login(r); login != "" && errors.Is(err, memory.ErrUnauthorized) {
		member, err = inTeam(s.store.MemberByLogin(r.Context(), login))
	}
	if err != nil {
		return memory.Picture{}, err
	}
	teams := make([]string, 0, len(member.Teams))
	for _, team := range member.Teams {
		teams = append(teams, team.ID)
	}
	return s.store.Picture(r.Context(), member.ID, teams, r.PathValue("id"))
}

// login is who the proxy says is asking. Without a proxy that sets the header anyone could.
func (s *Server) login(r *http.Request) string {
	if s.loginHeader == "" {
		return ""
	}
	return r.Header.Get(s.loginHeader)
}

func (s *Server) showPicture(find func(*http.Request) (memory.Picture, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		picture, err := find(r)
		if err != nil {
			s.reply(func(*http.Request) (any, error) { return nil, noPicture(err) }).ServeHTTP(w, r)
			return
		}
		header := w.Header()
		header.Set("Content-Type", pictureType)
		header.Set("Content-Length", strconv.Itoa(len(picture.WebP)))
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Content-Security-Policy", "default-src 'none'")
		// Another site must not show it, and a browser must not keep it after its note is gone.
		header.Set("Cross-Origin-Resource-Policy", "same-origin")
		header.Set("Cache-Control", "private, no-store")
		if _, err = w.Write(picture.WebP); err != nil {
			s.log.Warn("answer_not_sent", zap.String("path", r.URL.Path), zap.String("error", postgres.ErrorCode(err)))
		}
	})
}
