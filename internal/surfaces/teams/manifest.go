package teams

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	// ManifestVersion is the Teams app manifest schema the package uses.
	ManifestVersion = "1.19"
	manifestSchema  = "https://developer.microsoft.com/json-schemas/teams/v" + ManifestVersion + "/MicrosoftTeams.schema.json"

	// Files of the app package.
	manifestFile = "manifest.json"
	colorIcon    = "color.png"
	outlineIcon  = "outline.png"

	// Icon sizes Teams asks for, in pixels.
	colorIconSize   = 192
	outlineIconSize = 32

	// Limits of the manifest schema, in characters.
	maxShortName     = 30
	maxDeveloperName = 32
)

// BotScopes are where the bot can be installed: a personal chat, a team's
// channels and a group chat.
var BotScopes = []string{"personal", "team", "groupChat"}

var guidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// PackageOptions are the parts of the app package an operator may change.
type PackageOptions struct {
	// Name is how the bot is called in Teams. Default kōjō.
	Name string
	// Version is the app's version. Teams wants a higher one to update an
	// installed app. Default 1.0.0.
	Version string
	// Developer is the organization that runs the bot. Default kōjō.
	Developer string
	// PrivacyURL and TermsURL are shown on the app's page in Teams. The
	// manifest requires both; they default to the public URL.
	PrivacyURL string
	TermsURL   string
}

type manifest struct {
	Schema          string            `json:"$schema"`
	ManifestVersion string            `json:"manifestVersion"`
	Version         string            `json:"version"`
	ID              string            `json:"id"`
	Developer       manifestDeveloper `json:"developer"`
	Name            manifestText      `json:"name"`
	Description     manifestText      `json:"description"`
	Icons           manifestIcons     `json:"icons"`
	AccentColor     string            `json:"accentColor"`
	Bots            []manifestBot     `json:"bots"`
	ValidDomains    []string          `json:"validDomains"`
}

type manifestDeveloper struct {
	Name          string `json:"name"`
	WebsiteURL    string `json:"websiteUrl"`
	PrivacyURL    string `json:"privacyUrl"`
	TermsOfUseURL string `json:"termsOfUseUrl"`
}

type manifestText struct {
	Short string `json:"short"`
	Full  string `json:"full"`
}

type manifestIcons struct {
	Outline string `json:"outline"`
	Color   string `json:"color"`
}

type manifestBot struct {
	BotID              string   `json:"botId"`
	Scopes             []string `json:"scopes"`
	SupportsFiles      bool     `json:"supportsFiles"`
	IsNotificationOnly bool     `json:"isNotificationOnly"`
}

// Manifest returns manifest.json of the Teams app: one bot, the app ID of
// the Azure Bot registration, installable in personal chats, teams and group
// chats. The app's own ID is the bot's app ID.
func Manifest(appID, publicURL string, o PackageOptions) ([]byte, error) {
	appID = strings.TrimSpace(appID)
	if !guidRe.MatchString(appID) {
		return nil, fmt.Errorf("teams: app ID %q is not a GUID (it is the Microsoft App ID of the Azure Bot)", appID)
	}
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(publicURL), "/"))
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("teams: public URL %q is not an https URL; Teams only calls HTTPS endpoints", publicURL)
	}
	site := u.String()

	name := firstNonEmpty(strings.TrimSpace(o.Name), "kōjō")
	if n := len([]rune(name)); n > maxShortName {
		return nil, fmt.Errorf("teams: the name has %d characters, a Teams app name has at most %d", n, maxShortName)
	}
	developer := firstNonEmpty(strings.TrimSpace(o.Developer), "kōjō")
	if n := len([]rune(developer)); n > maxDeveloperName {
		return nil, fmt.Errorf("teams: the developer name has %d characters, Teams allows %d", n, maxDeveloperName)
	}
	privacy := firstNonEmpty(strings.TrimSpace(o.PrivacyURL), site)
	terms := firstNonEmpty(strings.TrimSpace(o.TermsURL), site)
	for _, l := range []struct{ what, raw string }{{"privacy URL", privacy}, {"terms URL", terms}} {
		if p, err := url.Parse(l.raw); err != nil || p.Scheme != "https" || p.Host == "" {
			return nil, fmt.Errorf("teams: %s %q is not an https URL", l.what, l.raw)
		}
	}

	m := manifest{
		Schema:          manifestSchema,
		ManifestVersion: ManifestVersion,
		Version:         firstNonEmpty(strings.TrimSpace(o.Version), "1.0.0"),
		ID:              strings.ToLower(appID),
		Developer: manifestDeveloper{
			Name:          developer,
			WebsiteURL:    site,
			PrivacyURL:    privacy,
			TermsOfUseURL: terms,
		},
		Name: manifestText{Short: name, Full: name + ", the software factory"},
		Description: manifestText{
			Short: "Ask kōjō to fix bugs, build features and review pull requests.",
			Full: "kōjō is a self-hosted software factory. Write to the bot in a personal chat, or mention it in a channel or a group chat, " +
				"to ask for a bug fix, a feature, a review or an audit of a repository. It answers in the thread and asks for approval " +
				"with buttons before it opens or merges a pull request. What a request may do depends on the sender's role in kōjō.",
		},
		Icons:       manifestIcons{Outline: outlineIcon, Color: colorIcon},
		AccentColor: "#111418",
		Bots: []manifestBot{{
			BotID:  strings.ToLower(appID),
			Scopes: BotScopes,
		}},
		ValidDomains: []string{u.Hostname()},
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// Package returns the Teams app package: a zip with manifest.json and the
// two icons Teams requires, a 192×192 color icon and a 32×32 outline icon.
// It is what gets uploaded to Teams to install the bot.
func Package(appID, publicURL string, o PackageOptions) ([]byte, error) {
	m, err := Manifest(appID, publicURL, o)
	if err != nil {
		return nil, err
	}
	colorPNG, err := encodePNG(ColorIcon())
	if err != nil {
		return nil, err
	}
	outlinePNG, err := encodePNG(OutlineIcon())
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	// A fixed time, so that the same input gives the same package.
	stamp := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, f := range []struct {
		name string
		data []byte
	}{{manifestFile, m}, {colorIcon, colorPNG}, {outlineIcon, outlinePNG}} {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: f.name, Method: zip.Deflate, Modified: stamp})
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// The mark of kōjō on a 64 unit canvas: two bars and three blocks between
// them. Only the middle block is ever orange.
var mark = []struct {
	x, y, w, h float64
	accent     bool
}{
	{6, 8, 52, 9, false},
	{25, 19, 14, 7, false},
	{25, 28, 14, 7, true},
	{25, 37, 14, 7, false},
	{6, 46, 52, 9, false},
}

var (
	ink    = color.NRGBA{R: 0x11, G: 0x14, B: 0x18, A: 0xFF}
	paper  = color.NRGBA{R: 0xF4, G: 0xF4, B: 0xF2, A: 0xFF}
	signal = color.NRGBA{R: 0xFF, G: 0x5A, B: 0x1F, A: 0xFF}
	white  = color.NRGBA{R: 0xFF, G: 0xFF, B: 0xFF, A: 0xFF}
)

// ColorIcon is the app's color icon: the mark on a full square, whose
// corners Teams rounds itself.
func ColorIcon() image.Image {
	return drawMark(colorIconSize, ink, 12, 0.625, func(accent bool) color.NRGBA {
		if accent {
			return signal
		}
		return paper
	})
}

// OutlineIcon is the app's outline icon: the mark in white on a transparent
// background, as Teams requires.
func OutlineIcon() image.Image {
	return drawMark(outlineIconSize, color.NRGBA{}, 0, 1, func(bool) color.NRGBA { return white })
}

// drawMark draws the mark on a square of size pixels. The mark is scaled and
// moved by offset on its 64 unit canvas first. Each pixel is the average of
// 4×4 samples, which smooths edges that fall between pixels.
func drawMark(size int, background color.NRGBA, offset, scale float64, fill func(accent bool) color.NRGBA) image.Image {
	const samples = 4
	unit := 64.0 / float64(size*samples) // canvas units per sample
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	for py := range size {
		for px := range size {
			var r, g, b, a float64
			for sy := range samples {
				for sx := range samples {
					x := (float64(px*samples+sx) + 0.5) * unit
					y := (float64(py*samples+sy) + 0.5) * unit
					c := background
					for _, m := range mark {
						x0, y0 := offset+m.x*scale, offset+m.y*scale
						if x >= x0 && x < x0+m.w*scale && y >= y0 && y < y0+m.h*scale {
							c = fill(m.accent)
							break
						}
					}
					alpha := float64(c.A)
					r, g, b, a = r+float64(c.R)*alpha, g+float64(c.G)*alpha, b+float64(c.B)*alpha, a+alpha
				}
			}
			if a == 0 {
				continue
			}
			n := float64(samples * samples)
			img.SetNRGBA(px, py, color.NRGBA{R: uint8(r/a + 0.5), G: uint8(g/a + 0.5), B: uint8(b/a + 0.5), A: uint8(a/n + 0.5)})
		}
	}
	return img
}

func encodePNG(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
