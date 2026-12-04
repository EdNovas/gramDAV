package webdav

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"gramdav/internal/tree"
)

const (
	nsDAV = "DAV:"
	nsOC  = "http://owncloud.org/ns"
)

var (
	propResourceType  = xml.Name{Space: nsDAV, Local: "resourcetype"}
	propLastModified  = xml.Name{Space: nsDAV, Local: "getlastmodified"}
	propContentLength = xml.Name{Space: nsDAV, Local: "getcontentlength"}
)

// allProps are the properties returned for <allprop/> or an empty body.
var allProps = []xml.Name{propResourceType, propLastModified, propContentLength}

// propfindBody is a PROPFIND request body.
type propfindBody struct {
	XMLName xml.Name  `xml:"DAV: propfind"`
	AllProp *struct{} `xml:"DAV: allprop"`
	Prop    *struct {
		Names []struct {
			XMLName xml.Name
		} `xml:",any"`
	} `xml:"DAV: prop"`
}

// parsePropfind returns the requested property names; nil means allprop.
func parsePropfind(r io.Reader) ([]xml.Name, error) {
	var body propfindBody
	err := xml.NewDecoder(r).Decode(&body)
	if errors.Is(err, io.EOF) {
		return nil, nil // empty body: allprop
	}
	if err != nil {
		return nil, err
	}
	if body.Prop == nil || body.AllProp != nil {
		return nil, nil
	}
	names := make([]xml.Name, 0, len(body.Prop.Names))
	for _, n := range body.Prop.Names {
		names = append(names, n.XMLName)
	}
	return names, nil
}

// multistatus builds a 207 Multi-Status response body.
type multistatus struct {
	buf bytes.Buffer
}

func newMultistatus() *multistatus {
	m := &multistatus{}
	m.buf.WriteString(`<?xml version="1.0" encoding="utf-8"?>` + "\n")
	m.buf.WriteString(`<d:multistatus xmlns:d="DAV:" xmlns:oc="` + nsOC + `">`)
	return m
}

// propstat is one group of properties sharing a status.
type propstat struct {
	status int
	props  []prop
}

// prop is a property name and its value as inner XML.
type prop struct {
	name  xml.Name
	inner string
}

func (m *multistatus) response(href string, stats ...propstat) {
	m.buf.WriteString("<d:response><d:href>")
	xml.EscapeText(&m.buf, []byte(href))
	m.buf.WriteString("</d:href>")
	for _, ps := range stats {
		if len(ps.props) == 0 {
			continue
		}
		m.buf.WriteString("<d:propstat><d:prop>")
		for _, p := range ps.props {
			writeElement(&m.buf, p.name, p.inner)
		}
		fmt.Fprintf(&m.buf, "</d:prop><d:status>HTTP/1.1 %d %s</d:status></d:propstat>", ps.status, http.StatusText(ps.status))
	}
	m.buf.WriteString("</d:response>")
}

func (m *multistatus) send(w http.ResponseWriter) {
	m.buf.WriteString("</d:multistatus>\n")
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(m.buf.Len()))
	w.WriteHeader(http.StatusMultiStatus)
	w.Write(m.buf.Bytes())
}

// writeElement writes <name>inner</name> using the d: and oc: prefixes
// declared on the multistatus element, or a default namespace otherwise.
func writeElement(b *bytes.Buffer, name xml.Name, inner string) {
	var open, close string
	switch name.Space {
	case nsDAV:
		open, close = "d:"+name.Local, "d:"+name.Local
	case nsOC:
		open, close = "oc:"+name.Local, "oc:"+name.Local
	default:
		var ns bytes.Buffer
		xml.EscapeText(&ns, []byte(name.Space))
		open, close = name.Local+` xmlns="`+ns.String()+`"`, name.Local
	}
	if inner == "" {
		fmt.Fprintf(b, "<%s/>", open)
		return
	}
	fmt.Fprintf(b, "<%s>%s</%s>", open, inner, close)
}

func escapeText(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// nodeProps splits the requested properties of n into found (200) and not
// found (404). names nil means allprop.
func nodeProps(n tree.Node, names []xml.Name) (found, missing []prop) {
	explicit := names != nil
	if !explicit {
		names = allProps
	}
	for _, name := range names {
		inner, ok := nodeProp(n, name)
		switch {
		case ok:
			found = append(found, prop{name: name, inner: inner})
		case explicit:
			missing = append(missing, prop{name: name})
		}
	}
	return found, missing
}

func nodeProp(n tree.Node, name xml.Name) (inner string, ok bool) {
	switch name {
	case propResourceType:
		if n.IsDir {
			return "<d:collection/>", true
		}
		return "", true
	case propLastModified:
		return n.ModTime.UTC().Format(http.TimeFormat), true
	case propContentLength:
		if n.IsDir {
			return "", false
		}
		return strconv.FormatInt(n.Size, 10), true
	}
	return "", false
}
