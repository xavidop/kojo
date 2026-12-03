package teams

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestManifest(t *testing.T) {
	t.Parallel()
	b, err := Manifest(strings.ToUpper(testAppID), "https://kojo.example.com/", PackageOptions{})
	require.NoError(t, err)

	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
	// What the manifest schema requires of an app with a bot.
	for _, key := range []string{"manifestVersion", "version", "id", "developer", "name", "description", "icons", "accentColor"} {
		assert.Contains(t, m, key)
	}
	assert.Equal(t, "https://developer.microsoft.com/json-schemas/teams/v1.19/MicrosoftTeams.schema.json", m["$schema"])
	assert.Equal(t, "1.19", m["manifestVersion"])
	assert.Equal(t, "1.0.0", m["version"])
	assert.Equal(t, testAppID, m["id"], "the app's ID is the bot's app ID, in lower case")
	assert.Equal(t, map[string]any{
		"name":          "kōjō",
		"websiteUrl":    "https://kojo.example.com",
		"privacyUrl":    "https://kojo.example.com",
		"termsOfUseUrl": "https://kojo.example.com",
	}, m["developer"])
	assert.Equal(t, map[string]any{"outline": "outline.png", "color": "color.png"}, m["icons"])
	assert.Regexp(t, `^#[0-9a-fA-F]{6}$`, m["accentColor"])
	assert.Equal(t, []any{"kojo.example.com"}, m["validDomains"])

	name := m["name"].(map[string]any)
	assert.Equal(t, "kōjō", name["short"])
	assert.NotEmpty(t, name["full"])
	assert.LessOrEqual(t, len([]rune(name["full"].(string))), 100)
	description := m["description"].(map[string]any)
	assert.LessOrEqual(t, len([]rune(description["short"].(string))), 80)
	assert.NotEmpty(t, description["full"])
	assert.LessOrEqual(t, len([]rune(description["full"].(string))), 4000)

	bots := m["bots"].([]any)
	require.Len(t, bots, 1)
	assert.Equal(t, map[string]any{
		"botId":              testAppID,
		"scopes":             []any{"personal", "team", "groupChat"},
		"supportsFiles":      false,
		"isNotificationOnly": false,
	}, bots[0])
}

func TestManifestOptions(t *testing.T) {
	t.Parallel()
	b, err := Manifest(testAppID, "https://kojo.example.com:8443/base", PackageOptions{
		Name: "Factory", Version: "1.2.0", Developer: "Acme Platform", PrivacyURL: "https://acme.example.com/privacy", TermsURL: "https://acme.example.com/terms",
	})
	require.NoError(t, err)
	var m struct {
		Version   string
		Name      struct{ Short, Full string }
		Developer struct{ Name, WebsiteURL, PrivacyURL, TermsOfUseURL string }
		Valid     []string `json:"validDomains"`
	}
	require.NoError(t, json.Unmarshal(b, &m))
	assert.Equal(t, "1.2.0", m.Version)
	assert.Equal(t, "Factory", m.Name.Short)
	assert.Equal(t, "Acme Platform", m.Developer.Name)
	assert.Equal(t, "https://kojo.example.com:8443/base", m.Developer.WebsiteURL)
	assert.Equal(t, "https://acme.example.com/privacy", m.Developer.PrivacyURL)
	assert.Equal(t, "https://acme.example.com/terms", m.Developer.TermsOfUseURL)
	assert.Equal(t, []string{"kojo.example.com"}, m.Valid, "a domain, without the port")
}

func TestManifestRefusals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, appID, publicURL string
		opts                   PackageOptions
		want                   string
	}{
		{"no app ID", "", "https://kojo.example.com", PackageOptions{}, "not a GUID"},
		{"an app ID that is no GUID", "kojo-bot", "https://kojo.example.com", PackageOptions{}, "not a GUID"},
		{"no public URL", testAppID, "", PackageOptions{}, "not an https URL"},
		{"a public URL over http", testAppID, "http://kojo.example.com", PackageOptions{}, "not an https URL"},
		{"a long name", testAppID, "https://kojo.example.com", PackageOptions{Name: strings.Repeat("k", 31)}, "at most 30"},
		{"a long developer name", testAppID, "https://kojo.example.com", PackageOptions{Developer: strings.Repeat("d", 33)}, "allows 32"},
		{"a privacy URL over http", testAppID, "https://kojo.example.com", PackageOptions{PrivacyURL: "http://acme.example.com/privacy"}, "privacy URL"},
		{"a terms URL that is no URL", testAppID, "https://kojo.example.com", PackageOptions{TermsURL: "terms.txt"}, "terms URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Package(tt.appID, tt.publicURL, tt.opts)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestPackage(t *testing.T) {
	t.Parallel()
	pkg, err := Package(testAppID, "https://kojo.example.com", PackageOptions{})
	require.NoError(t, err)

	zr, err := zip.NewReader(bytes.NewReader(pkg), int64(len(pkg)))
	require.NoError(t, err)
	files := map[string][]byte{}
	for _, f := range zr.File {
		assert.NotContains(t, f.Name, "/", "Teams wants the files at the root of the package")
		rc, err := f.Open()
		require.NoError(t, err)
		data, err := io.ReadAll(rc)
		require.NoError(t, err)
		require.NoError(t, rc.Close())
		files[f.Name] = data
	}
	require.Len(t, files, 3)

	manifest, err := Manifest(testAppID, "https://kojo.example.com", PackageOptions{})
	require.NoError(t, err)
	assert.Equal(t, manifest, files["manifest.json"])

	colorIcon, err := png.Decode(bytes.NewReader(files["color.png"]))
	require.NoError(t, err)
	assert.Equal(t, image.Rect(0, 0, 192, 192), colorIcon.Bounds())
	outline, err := png.Decode(bytes.NewReader(files["outline.png"]))
	require.NoError(t, err)
	assert.Equal(t, image.Rect(0, 0, 32, 32), outline.Bounds())

	again, err := Package(testAppID, "https://kojo.example.com", PackageOptions{})
	require.NoError(t, err)
	assert.Equal(t, pkg, again, "the same input gives the same package")
}

func TestIcons(t *testing.T) {
	t.Parallel()

	t.Run("the color icon is a full square", func(t *testing.T) {
		t.Parallel()
		img := ColorIcon()
		colors := map[color.NRGBA]int{}
		for y := range 192 {
			for x := range 192 {
				c := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
				require.EqualValues(t, 0xFF, c.A, "no transparency at %d,%d: Teams rounds the corners itself", x, y)
				colors[c]++
			}
		}
		assert.Equal(t, ink, color.NRGBAModel.Convert(img.At(0, 0)))
		assert.Equal(t, ink, color.NRGBAModel.Convert(img.At(191, 191)))
		assert.Positive(t, colors[paper], "the bars")
		assert.Positive(t, colors[signal], "the middle block")
		assert.Equal(t, signal, color.NRGBAModel.Convert(img.At(96, 96)), "only the middle block is orange")
		assert.Greater(t, colors[ink], colors[paper], "the mark keeps clear space around it")
	})

	t.Run("the outline icon is white on transparent", func(t *testing.T) {
		t.Parallel()
		img := OutlineIcon()
		var opaque, clear int
		for y := range 32 {
			for x := range 32 {
				c := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
				if c.A == 0 {
					clear++
					continue
				}
				assert.Equal(t, color.NRGBA{R: 0xFF, G: 0xFF, B: 0xFF, A: c.A}, c, "every visible pixel at %d,%d is white", x, y)
				opaque++
			}
		}
		assert.Positive(t, opaque)
		assert.Greater(t, clear, opaque)
		assert.Zero(t, color.NRGBAModel.Convert(img.At(0, 0)).(color.NRGBA).A, "the corners are transparent")
		assert.EqualValues(t, 0xFF, color.NRGBAModel.Convert(img.At(16, 16)).(color.NRGBA).A, "the middle block")
	})
}
