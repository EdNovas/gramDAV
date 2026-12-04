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
	propResourceType   = xml.Name{Space: nsDAV, Local: "resourcetype"}
	propLastModified   = xml.Name{Space: nsDAV, Local: "getlastmodified"}
	propContentLength  = xml.Name{Space: nsDAV, Local: "getcontentlength"}
	propChecksums      = xml.Name{Space: nsOC, Local: "checksums"}
	propQuotaUsed      = xml.Name{Space: nsDAV, Local: "quota-used-bytes"}
	propQuotaAvailable = xml.Name{Space: nsDAV, Local: "quota-available-bytes"}
)

// allProps are the properties returned for <allprop/> or an empty body.
// RFC 4331 keeps the quota properties out of allprop.
var allProps = []xml.Name{propResourceType, propLastModified, propContentLength}

// emptySHA1 is the SHA-1 of no bytes: the checksum of every empty file.
const emptySHA1 = "da39a3ee5e6b4b0d3255bfef95601890afd80709"

// sha1Of returns a file's SHA-1 in hex, if known. rclone's nextcloud mode
// needs one for every file it writes.
func sha1Of(n tree.Node) (string, bool) {
	// Ticket 01 stores no content, so only empty files have a known checksum.
	if n.IsDir || n.Size != 0 {
		return "", false
	}
	return emptySHA1, true
}

// propfindBody is a PROPFIND request body.
type propfindBody struct {
	XMLName xml.Name  `xml:"DAV: propfind"`
	AllProp *struct{} `xml:"DAV: allprop"`
	Prop    *propList `xml:"DAV: prop"`
}

// propList is the content of a <prop> element.
type propList struct {
	Props []propValue `xml:",any"`
}

type propValue struct {
	XMLName xml.Name
	Value   string `xml:",chardata"`
}

// propertyUpdate is a PROPPATCH request body.
type propertyUpdate struct {
	XMLName xml.Name `xml:"DAV: propertyupdate"`
	Set     []struct {
		Prop propList `xml:"DAV: prop"`
	} `xml:"DAV: set"`
	Remove []struct {
		Prop propList `xml:"DAV: prop"`
	} `xml:"DAV: remove"`
}

// propLastModifiedSet is the property Nextcloud clients set, in Unix
// seconds, to change a modification time.
var propLastModifiedSet = xml.Name{Space: nsDAV, Local: "lastmodified"}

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
	names := make([]xml.Name, 0, len(body.Prop.Props))
	for _, p := range body.Prop.Props {
		names = append(names, p.XMLName)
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

// quota computes the quota properties at most once per request, and only if
// they are asked for.
type quota struct {
	total int64
	usage func() (int64, error)
	done  bool
	used  int64
	err   error
}

func (q *quota) get() (used, available int64, err error) {
	if !q.done {
		q.used, q.err = q.usage()
		q.done = true
	}
	return q.used, max(q.total-q.used, 0), q.err
}

// nodeProps splits the requested properties of n into found (200) and not
// found (404). names nil means allprop.
func nodeProps(n tree.Node, names []xml.Name, q *quota) (found, missing []prop, err error) {
	explicit := names != nil
	if !explicit {
		names = allProps
	}
	for _, name := range names {
		inner, ok, err := nodeProp(n, name, q)
		if err != nil {
			return nil, nil, err
		}
		switch {
		case ok:
			found = append(found, prop{name: name, inner: inner})
		case explicit:
			missing = append(missing, prop{name: name})
		}
	}
	return found, missing, nil
}

func nodeProp(n tree.Node, name xml.Name, q *quota) (inner string, ok bool, err error) {
	switch name {
	case propResourceType:
		if n.IsDir {
			return "<d:collection/>", true, nil
		}
		return "", true, nil
	case propLastModified:
		return n.ModTime.UTC().Format(http.TimeFormat), true, nil
	case propContentLength:
		if n.IsDir {
			return "", false, nil
		}
		return strconv.FormatInt(n.Size, 10), true, nil
	case propChecksums:
		sum, ok := sha1Of(n)
		if !ok {
			return "", false, nil
		}
		return "<oc:checksum>SHA1:" + sum + "</oc:checksum>", true, nil
	case propQuotaUsed, propQuotaAvailable:
		// RFC 4331 defines them on collections only.
		if !n.IsDir {
			return "", false, nil
		}
		used, available, err := q.get()
		if err != nil {
			return "", false, err
		}
		if name == propQuotaUsed {
			return strconv.FormatInt(used, 10), true, nil
		}
		return strconv.FormatInt(available, 10), true, nil
	}
	return "", false, nil
}
