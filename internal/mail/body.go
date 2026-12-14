package mail

import (
	"bytes"
	"cmp"
	"io"
	"strings"

	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset" // decode non-UTF-8 parts of PGP/MIME bodies
	"golang.org/x/net/html"
)

type body struct {
	text         string
	html         string
	textFromHTML bool
	attachments  []Attachment
	signedMIME   bool
}

// parseBody reads a decrypted body. Proton stores most mail as a bare
// text/plain or text/html body (attachments are separate); mail that arrived
// PGP/MIME-encrypted is stored as the whole decrypted MIME tree.
func parseBody(mimeType string, plain []byte) (body, error) {
	var b body

	switch {
	case strings.HasPrefix(mimeType, "multipart/"):
		if err := b.walkMIME(plain); err != nil {
			return body{}, err
		}
	case mimeType == "text/html":
		b.html = string(plain)
	default:
		b.text = string(plain)
	}

	if b.text == "" && b.html != "" {
		b.text, b.textFromHTML = htmlText(b.html), true
	}

	return b, nil
}

func (b *body) walkMIME(plain []byte) error {
	ent, err := message.Read(bytes.NewReader(plain))
	if ent == nil {
		return err
	}

	return ent.Walk(func(_ []int, part *message.Entity, err error) error {
		if err != nil && !message.IsUnknownCharset(err) && !message.IsUnknownEncoding(err) {
			return err
		}

		typ, params, _ := part.Header.ContentType()
		disp, dparams, _ := part.Header.ContentDisposition()

		if typ == "multipart/signed" {
			b.signedMIME = true
		}

		if strings.HasPrefix(typ, "multipart/") {
			return nil
		}

		name := cmp.Or(dparams["filename"], params["name"])

		data, err := io.ReadAll(io.LimitReader(part.Body, int64(len(plain))+1))
		if err != nil {
			return err
		}

		switch {
		case disp != "attachment" && name == "" && typ == "text/plain" && b.text == "":
			b.text = string(data)
		case disp != "attachment" && name == "" && typ == "text/html" && b.html == "":
			b.html = string(data)
		case typ == "application/pgp-signature":
		default:
			b.attachments = append(b.attachments, Attachment{
				Name:        name,
				Size:        int64(len(data)),
				MIMEType:    typ,
				Disposition: disp,
				ContentID:   strings.Trim(part.Header.Get("Content-Id"), "<>"),
				Embedded:    true,
			})
		}

		return nil
	})
}

// blockTags end a line when HTML is rendered as text.
var blockTags = map[string]bool{
	"p": true, "div": true, "br": true, "tr": true, "li": true, "table": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"blockquote": true, "pre": true, "hr": true, "ul": true, "ol": true,
}

// htmlText renders an HTML body as plain text for readers that want text:
// tags dropped, scripts and styles skipped, block elements on their own
// lines.
func htmlText(src string) string {
	z := html.NewTokenizer(strings.NewReader(src))

	var (
		sb   strings.Builder
		skip int
	)

	newline := func() {
		if s := sb.String(); s != "" && !strings.HasSuffix(s, "\n") {
			sb.WriteByte('\n')
		}
	}

	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			return tidyText(sb.String())
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			name, _ := z.TagName()
			tag := string(name)

			if tag == "script" || tag == "style" || tag == "head" {
				if tt == html.StartTagToken {
					skip++
				} else if tt == html.EndTagToken && skip > 0 {
					skip--
				}

				continue
			}

			if blockTags[tag] {
				newline()
			}
		case html.TextToken:
			if skip == 0 {
				sb.WriteString(collapseSpace(string(z.Text())))
			}
		}
	}
}

func collapseSpace(s string) string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		if s != "" {
			return " "
		}

		return ""
	}

	out := strings.Join(fields, " ")
	if strings.TrimLeft(s, " \t\r\n") != s {
		out = " " + out
	}

	if strings.TrimRight(s, " \t\r\n") != s {
		out += " "
	}

	return out
}

func tidyText(s string) string {
	lines := strings.Split(s, "\n")

	out := lines[:0]
	blank := 0

	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" {
			blank++
			if blank > 1 {
				continue
			}
		} else {
			blank = 0
		}

		out = append(out, l)
	}

	return strings.TrimSpace(strings.Join(out, "\n"))
}
