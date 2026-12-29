package webdav

import (
	"encoding/xml"
	"net/url"
	"strconv"
	"strings"
)

const (
	propfindQuotaBody = `<?xml version="1.0" encoding="utf-8"?>` +
		`<D:propfind xmlns:D="DAV:"><D:prop><D:quota-available-bytes/><D:quota-used-bytes/></D:prop></D:propfind>`
	propfindStatBody = `<?xml version="1.0" encoding="utf-8"?>` +
		`<D:propfind xmlns:D="DAV:"><D:prop><D:resourcetype/><D:displayname/><D:getcontentlength/><D:getetag/></D:prop></D:propfind>`
)

type multistatus struct {
	Responses []davResponse `xml:"response"`
}

type davResponse struct {
	Href      string        `xml:"href"`
	PropStats []davPropStat `xml:"propstat"`
	Status    string        `xml:"status"`
}

type davPropStat struct {
	Prop   davProp `xml:"prop"`
	Status string  `xml:"status"`
}

type davProp struct {
	ResourceType        *davResourceType `xml:"resourcetype"`
	DisplayName         string           `xml:"displayname"`
	GetContentLength    string           `xml:"getcontentlength"`
	GetETag             string           `xml:"getetag"`
	QuotaAvailableBytes string           `xml:"quota-available-bytes"`
	QuotaUsedBytes      string           `xml:"quota-used-bytes"`
}

type davResourceType struct {
	Collection *struct{} `xml:"collection"`
}

type parsedEntry struct {
	rel          string
	isFolder     bool
	size         int64
	etag         string
	displayName  string
	quotaAvail   int64
	hasAvail     bool
	quotaUsed    int64
	hasUsed      bool
	found200     bool
	responseCode int
}

func parseMultistatus(raw []byte) (multistatus, error) {
	var ms multistatus
	if err := xml.Unmarshal(raw, &ms); err != nil {
		return multistatus{}, err
	}
	return ms, nil
}

func parseHTTPStatusLine(line string) int {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0
	}
	code, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0
	}
	return code
}

func parseEntry(resp davResponse, rel string) parsedEntry {
	e := parsedEntry{
		rel:          rel,
		responseCode: parseHTTPStatusLine(resp.Status),
	}
	for _, ps := range resp.PropStats {
		code := parseHTTPStatusLine(ps.Status)
		if code != 200 {
			continue
		}
		e.found200 = true
		if ps.Prop.ResourceType != nil && ps.Prop.ResourceType.Collection != nil {
			e.isFolder = true
		}
		if dn := strings.TrimSpace(ps.Prop.DisplayName); dn != "" && e.displayName == "" {
			e.displayName = dn
		}
		if cl := strings.TrimSpace(ps.Prop.GetContentLength); cl != "" {
			if n, err := strconv.ParseInt(cl, 10, 64); err == nil && n >= 0 {
				e.size = n
			}
		}
		if tag := strings.TrimSpace(ps.Prop.GetETag); tag != "" {
			e.etag = tag
		}
		if qa := strings.TrimSpace(ps.Prop.QuotaAvailableBytes); qa != "" {
			if n, err := strconv.ParseInt(qa, 10, 64); err == nil && n >= 0 {
				e.quotaAvail = n
				e.hasAvail = true
			}
		}
		if qu := strings.TrimSpace(ps.Prop.QuotaUsedBytes); qu != "" {
			if n, err := strconv.ParseInt(qu, 10, 64); err == nil && n >= 0 {
				e.quotaUsed = n
				e.hasUsed = true
			}
		}
	}
	return e
}

// hrefToRelPath converts a WebDAV <D:href> into a jailed relative path under c.basePath.
// Returns ("", true, true) for the jailed root itself, (rel, false, true) for a valid
// jailed descendant, or ("", false, false) if outside the jail or malformed.
func (c *Client) hrefToRelPath(href string) (rel string, isRoot bool, ok bool) {
	href = strings.TrimSpace(href)
	if href == "" {
		return "", false, false
	}
	u, err := url.Parse(href)
	if err != nil || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", false, false
	}
	if u.Host != "" && !strings.EqualFold(u.Hostname(), c.endpoint.Hostname()) {
		return "", false, false
	}
	escapedPath := u.EscapedPath()
	if !strings.HasPrefix(escapedPath, "/") {
		return "", false, false
	}
	segs, ok := decodeEscapedSegments(escapedPath)
	if !ok {
		return "", false, false
	}
	if len(segs) < len(c.baseSegs) {
		return "", false, false
	}
	for i, baseSeg := range c.baseSegs {
		if segs[i] != baseSeg {
			return "", false, false
		}
	}
	rem := segs[len(c.baseSegs):]
	if len(rem) == 0 {
		return "", true, true
	}
	joined := strings.Join(rem, "/")
	clean, cerr := cleanRelPath(joined)
	if cerr != nil {
		return "", false, false
	}
	return clean, false, true
}

func decodeEscapedSegments(escapedPath string) ([]string, bool) {
	trimmed := strings.TrimPrefix(escapedPath, "/")
	trimmed = strings.TrimSuffix(trimmed, "/")
	if trimmed == "" {
		return nil, true
	}
	rawParts := strings.Split(trimmed, "/")
	out := make([]string, 0, len(rawParts))
	for _, rp := range rawParts {
		if rp == "" {
			return nil, false
		}
		dec, err := url.PathUnescape(rp)
		if err != nil {
			return nil, false
		}
		if dec == "" || dec == "." || dec == ".." || strings.ContainsAny(dec, "/\\#?") || hasControlChar(dec) {
			return nil, false
		}
		out = append(out, dec)
	}
	return out, true
}
