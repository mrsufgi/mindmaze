package claudemem_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"mime/multipart"
	"net/http"
	"slices"
	"strings"
	"testing"
)

const (
	firstPicture  = "11111111-1111-4111-8111-111111111111"
	secondPicture = "22222222-2222-4222-8222-222222222222"
	loginHeader   = "X-Test-Login"
)

// webp is a picture of one pixel, made longer by extra bytes that a decoder skips.
func webp(t *testing.T, extra int) []byte {
	t.Helper()
	picture, err := base64.StdEncoding.DecodeString("UklGRhoAAABXRUJQVlA4TA0AAAAvAAAAEAcQERGIiP4HAA==")
	if err != nil {
		t.Fatal(err)
	}
	if extra > 0 {
		picture = binary.LittleEndian.AppendUint32(append(picture, "EXIF"...), uint32(extra))
		picture = append(picture, make([]byte, extra)...)
		binary.LittleEndian.PutUint32(picture[4:], uint32(len(picture)-8))
	}
	return picture
}

// manifest is what the client sends beside a picture.
func manifest(id string, picture []byte) map[string]any {
	sum := sha256.Sum256(picture)
	return map[string]any{
		"version": 1, "id": id, "encoder": "sharp-0.35.5/vips-8.18.7",
		"provenance": map[string]any{"attachment_id": id, "recipe": "screenshot-v1"},
		"canonical":  map[string]any{"sha256": hex.EncodeToString(sum[:]), "width": 1, "height": 1, "byteLength": len(picture)},
	}
}

func (h *hub) upload(member string, about map[string]any, picture []byte) (status int, answer string) {
	h.Helper()
	sent, err := json.Marshal(about)
	if err != nil {
		h.Fatal(err)
	}
	body := &bytes.Buffer{}
	form := multipart.NewWriter(body)
	if err = form.WriteField("manifest", string(sent)); err != nil {
		h.Fatal(err)
	}
	file, err := form.CreateFormFile("canonical", "canonical.webp")
	if err != nil {
		h.Fatal(err)
	}
	if _, err = file.Write(picture); err != nil {
		h.Fatal(err)
	}
	if err = form.Close(); err != nil {
		h.Fatal(err)
	}
	header := owner(member)
	header.Set("Content-Type", form.FormDataContentType())
	return h.sendBytes(http.MethodPost, "/api/observation-media", header, body.Bytes())
}

// owner signs in as the client does for pictures: without the name of the member.
func owner(member string) http.Header {
	return http.Header{"Authorization": {"Bearer token of " + member}}
}

func withPictures(ids ...string) string {
	refs := make([]string, 0, len(ids))
	for _, id := range ids {
		refs = append(refs, fmt.Sprintf(`{"id":%q,"label":"event1_image1","inspection":"inspected"}`, id))
	}
	return `,"metadata":{"other":1,"cmem_media_v1":{"version":1,"attachments":[` + strings.Join(refs, ",") + `]}}`
}

func TestAMembersOtherDeviceGetsThePicture(t *testing.T) {
	h, picture := newHub(t), webp(t, 0)
	sum := sha256.Sum256(picture)
	copied := fmt.Sprintf(`{"sha256":%q,"width":1,"height":1,"byteLength":%d,"mimeType":"image/webp"}`, hex.EncodeToString(sum[:]), len(picture))
	want := canonical(t, fmt.Sprintf(`{"id":%q,"state":"ready","recipe":"screenshot-v1","encoder":"sharp-0.35.5/vips-8.18.7","viewer":%s,"llm":%s}`,
		firstPicture, copied, copied))
	for _, what := range []string{"upload", "the same upload again"} {
		status, answer := h.upload("dana", manifest(firstPicture, picture), picture)
		equal(t, what, http.StatusOK, status)
		equal(t, what, want, canonical(t, answer))
	}
	path := "/api/observation-media/" + firstPicture
	status, answer := h.send(http.MethodGet, path, owner("dana"), nil)
	equal(t, "describe", http.StatusOK, status)
	equal(t, "describe", want, canonical(t, answer))
	for _, variant := range []string{"/viewer", "/llm"} {
		_, shown, headers := h.sendWithHeaders(http.MethodGet, path+variant, owner("dana"), nil)
		equal(t, variant, string(picture), shown)
		equal(t, variant, "image/webp", headers.Get("Content-Type"))
	}

	h.share("dana", nil)
	h.push("dana", "1", 0, note("a", "The kiln", withPictures(firstPicture)))
	for _, tt := range []struct{ method, path string }{
		{http.MethodGet, path}, {http.MethodGet, path + "/viewer"}, {http.MethodDelete, path},
		{http.MethodGet, "/api/observation-media/" + secondPicture}, {http.MethodGet, path + "/other"},
	} {
		// The client reads only this code as a picture that may still come.
		status, answer = h.send(tt.method, tt.path, owner("omar"), nil)
		equal(t, tt.method+tt.path+" of a teammate", http.StatusNotFound, status)
		equal(t, tt.method+tt.path+" of a teammate", `{"code":"media_not_found","error":"media_not_found"}`, canonical(t, answer))
	}

	status, _ = h.send(http.MethodDelete, path, owner("dana"), nil)
	equal(t, "delete", http.StatusOK, status)
	status, _ = h.send(http.MethodGet, path, owner("dana"), nil)
	equal(t, "deleted", http.StatusNotFound, status)
}

func TestAnUploadThatIsNotThePictureItNamesIsRefused(t *testing.T) {
	h, picture := newHub(t), webp(t, 0)
	with := func(change func(map[string]any)) map[string]any {
		about := manifest(firstPicture, picture)
		change(about)
		return about
	}
	large := webp(t, 256<<10)
	huge := webp(t, 4<<20)
	text := []byte("<script>alert(1)</script>")
	for name, tt := range map[string]struct {
		about   map[string]any
		picture []byte
		status  int
		code    string
	}{
		"other bytes":       {with(func(map[string]any) {}), webp(t, 2), http.StatusUnprocessableEntity, "checksum_mismatch"},
		"not a picture":     {manifest(firstPicture, text), text, http.StatusUnsupportedMediaType, "unsupported_format"},
		"another size":      {with(func(m map[string]any) { m["canonical"].(map[string]any)["width"] = 2 }), picture, http.StatusBadRequest, "invalid_manifest"},
		"a path as its id":  {with(func(m map[string]any) { m["id"] = "../x" }), picture, http.StatusBadRequest, "invalid_manifest"},
		"an odd encoder":    {with(func(m map[string]any) { m["encoder"] = "x" }), picture, http.StatusBadRequest, "invalid_manifest"},
		"an unknown recipe": {with(func(m map[string]any) { m["provenance"].(map[string]any)["recipe"] = "x" }), picture, http.StatusBadRequest, "invalid_manifest"},
		// The client takes a small copy of at most 256 KiB, and this server makes no copies.
		"too large to pass on": {manifest(firstPicture, large), large, http.StatusRequestEntityTooLarge, "derivative_too_large"},
		"too large to read":    {manifest(firstPicture, huge), huge, http.StatusRequestEntityTooLarge, "upload_body_too_large"},
	} {
		status, answer := h.upload("dana", tt.about, tt.picture)
		equal(t, name, tt.status, status)
		equal(t, name, fmt.Sprintf(`{"code":%q,"error":%q}`, tt.code, tt.code), canonical(t, answer))
	}
	status, _ := h.upload("nobody", manifest(firstPicture, picture), picture)
	equal(t, "a wrong token", http.StatusUnauthorized, status)
	h.must(http.MethodPost, "/api/teambrain/cli/leave", "omar", map[string]any{})
	status, _ = h.upload("omar", manifest(firstPicture, picture), picture)
	equal(t, "whoever left", http.StatusUnauthorized, status)

	h.upload("dana", manifest(firstPicture, picture), picture)
	if err := h.store.Add(t.Context(), "Test team", []string{"omar"}); err != nil {
		t.Fatal(err)
	}
	other := webp(t, 2)
	status, _ = h.upload("omar", manifest(firstPicture, other), other)
	equal(t, "the id of another member's picture", http.StatusConflict, status)
	_, answer := h.send(http.MethodGet, "/api/observation-media/"+firstPicture+"/viewer", owner("dana"), nil)
	equal(t, "it is still theirs", string(picture), answer)
}

// open asks for a picture as a browser behind the proxy does.
func (h *hub) open(login, id string) int {
	h.Helper()
	status, _ := h.send(http.MethodGet, "/api/picture/"+id, http.Header{loginHeader: {login}}, nil)
	return status
}

func TestATeammateOpensThePicturesOfTheNotesTheyCanRead(t *testing.T) {
	h, picture := newHub(t), webp(t, 0)
	for member, login := range map[string]string{"dana": "Dana@Example.com", "omar": "omar@example.com"} {
		if err := h.store.SetLogin(t.Context(), member, login); err != nil {
			t.Fatal(err)
		}
	}
	h.upload("dana", manifest(firstPicture, picture), picture)
	h.upload("dana", manifest(secondPicture, picture), picture)
	h.share("dana", []string{"webapp"})
	const waiting = "33333333-3333-4333-8333-333333333333"
	h.push("dana", "1", 0,
		note("a", "The kiln", withPictures(secondPicture, firstPicture, waiting)),
		note("b", "No picture", `,"metadata":null`),
		note("c", "Odd metadata", `,"metadata":{"cmem_media_v1":{"attachments":[{"id":"x"}]}}`))
	equal(t, "notes", []string{"The kiln", "No picture", "Odd metadata"}, sortedLike(h.titles(), "The kiln", "No picture", "Odd metadata"))

	var id string
	if err := h.db.QueryRow(t.Context(), `SELECT id::text FROM observation WHERE title = 'The kiln'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	want := "\n  picture: http://hub.test/api/picture/" + secondPicture + "\n  picture: http://hub.test/api/picture/" + firstPicture + "\n"
	if text := h.answer("note:" + id).Text; !strings.Contains(text, want) || strings.Contains(text, waiting) {
		t.Errorf("the opened note does not link the two pictures that are here:\n%s", text)
	}

	_, shown, headers := h.sendWithHeaders(http.MethodGet, "/api/picture/"+firstPicture, http.Header{loginHeader: {"OMAR@example.com"}}, nil)
	equal(t, "the picture", string(picture), shown)
	for name, value := range map[string]string{
		"Content-Type": "image/webp", "X-Content-Type-Options": "nosniff", "Cache-Control": "private, no-store",
		"Content-Security-Policy": "default-src 'none'", "Cross-Origin-Resource-Policy": "same-origin",
	} {
		equal(t, name, value, headers.Get(name))
	}
	status, _ := h.send(http.MethodGet, "/api/picture/"+firstPicture, owner("omar"), nil)
	equal(t, "with a token", http.StatusOK, status)

	equal(t, "nobody", http.StatusUnauthorized, h.open("", firstPicture))
	equal(t, "a stranger", http.StatusUnauthorized, h.open("ivy@example.com", firstPicture))
	equal(t, "one that is not here", http.StatusNotFound, h.open("omar@example.com", waiting))

	// A note of Omar's that names the picture does not make it Omar's.
	h.share("omar", nil)
	h.push("dana", "1", 3, note("a", "The kiln", withPictures(secondPicture)))
	h.push("omar", "1", 0, note("a", "Mine", withPictures(firstPicture)))
	equal(t, "of no note any more", http.StatusNotFound, h.open("omar@example.com", firstPicture))
	equal(t, "still of a note", http.StatusOK, h.open("omar@example.com", secondPicture))
	equal(t, "one's own", http.StatusOK, h.open("dana@example.com", firstPicture))

	h.push("dana", "1", 4, note("a", "The kiln", withPictures(secondPicture)+`,"type":"sensitive"`))
	equal(t, "of a note of a private type", http.StatusNotFound, h.open("omar@example.com", secondPicture))
	h.push("dana", "1", 5, note("a", "The kiln", withPictures(secondPicture)))
	equal(t, "of the note shared again", http.StatusOK, h.open("omar@example.com", secondPicture))
	h.must(http.MethodPost, "/api/teambrain/cli/membership", "dana", map[string]any{"broadcasting": false, "projects": []string{}})
	equal(t, "after sharing ended", http.StatusNotFound, h.open("omar@example.com", secondPicture))

	h.must(http.MethodPost, "/api/teambrain/cli/leave", "dana", map[string]any{})
	var left int
	if err := h.db.QueryRow(t.Context(), `SELECT count(*) FROM picture`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	equal(t, "pictures of whoever left", 0, left)
	equal(t, "whoever left", http.StatusUnauthorized, h.open("dana@example.com", secondPicture))
}

// sortedLike puts got in the order of like, as notes of one moment have none.
func sortedLike(got []string, like ...string) []string {
	slices.SortFunc(got, func(a, b string) int { return slices.Index(like, a) - slices.Index(like, b) })
	return got
}

// The log is read again from its start after a new epoch, but the client sends each picture once.
func TestANewEpochKeepsThePictures(t *testing.T) {
	h, picture := newHub(t), webp(t, 0)
	h.upload("dana", manifest(firstPicture, picture), picture)
	h.push("dana", "1", 0, note("a", "The kiln", withPictures(firstPicture)))
	h.push("dana", "2", 0, note("a", "The kiln", withPictures(firstPicture)))
	status, _ := h.send(http.MethodGet, "/api/observation-media/"+firstPicture, owner("dana"), nil)
	equal(t, "the picture", http.StatusOK, status)
}

func TestWithoutALoginHeaderOnlyATokenOpensAPicture(t *testing.T) {
	h, picture := newHubAt(t, nil, ""), webp(t, 0)
	if err := h.store.SetLogin(t.Context(), "dana", "dana@example.com"); err != nil {
		t.Fatal(err)
	}
	h.upload("dana", manifest(firstPicture, picture), picture)
	equal(t, "a header nobody checks", http.StatusUnauthorized, h.open("dana@example.com", firstPicture))
	status, _ := h.send(http.MethodGet, "/api/picture/"+firstPicture, owner("dana"), nil)
	equal(t, "a token", http.StatusOK, status)
}
