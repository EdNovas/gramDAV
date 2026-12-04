// PROTOTYPE - 一次性验证代码，不是 gramDAV 的实现。全部数据只在内存里。
//
// 回答的问题：未修改的 rclone（vendor=nextcloud）能否走完分块上传、单块重试、
// Range、修改时间、哈希、移动、配额，以及小文件覆盖失败后会发生什么。
//
// 故障注入：
//
//	FAIL_CHUNK=n   第 n 个上传分块（从 1 数）第一次收到时返回 500
//	DELAY=秒       每个上传分块收完后延迟多久才响应；BEAT=秒 期间发送 102 心跳
//	LOCK_MOVES=n   提交用的 MOVE 前 n 次返回 423
//	LOSE=状态码    423 用完后，MOVE 丢弃上传并返回该状态码（模拟重启后状态丢失）
//	FAIL_PUT_CODE  FAIL_PUT 返回的状态码，默认 500
//	BUSY_CHUNK=n   每个上传分块前 n 次返回 503（可与 DELAY 同用，先拖延再返回）
//	FAIL_PUT=文本  路径包含该文本、且目标已存在的普通 PUT 总是返回 500
package main

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type node struct {
	dir   bool
	data  []byte
	mtime time.Time
	sha1  string
}

var (
	mu      sync.Mutex
	files   = map[string]*node{"/": {dir: true, mtime: time.Now()}}
	uploads = map[string]map[string][]byte{}
	failed  = map[string]bool{}
	locked  = map[string]int{}
	busy    = map[string]int{}
)

const (
	filesPrefix   = "/dav/files/u"
	uploadsPrefix = "/dav/uploads/u"
)

func newFile(data []byte, r *http.Request) *node {
	h := sha1.Sum(data)
	n := &node{data: data, mtime: time.Now(), sha1: hex.EncodeToString(h[:])}
	if t, err := strconv.ParseInt(r.Header.Get("X-OC-Mtime"), 10, 64); err == nil {
		n.mtime = time.Unix(t, 0)
	}
	return n
}

func props(p string, n *node) string {
	u := (&url.URL{Path: filesPrefix + p}).EscapedPath()
	rt, size := "", fmt.Sprintf("<d:getcontentlength>%d</d:getcontentlength>", len(n.data))
	sum := fmt.Sprintf("<oc:checksums><oc:checksum>SHA1:%s</oc:checksum></oc:checksums>", n.sha1)
	if n.dir {
		rt, size, sum = "<d:collection/>", "<d:quota-available-bytes>1099511627776</d:quota-available-bytes><d:quota-used-bytes>1024</d:quota-used-bytes>", ""
		if !strings.HasSuffix(u, "/") {
			u += "/"
		}
	}
	return fmt.Sprintf(`<d:response><d:href>%s</d:href><d:propstat><d:prop><d:resourcetype>%s</d:resourcetype><d:getlastmodified>%s</d:getlastmodified>%s%s</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`,
		u, rt, n.mtime.UTC().Format(http.TimeFormat), size, sum)
}

func multistatus(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(207)
	fmt.Fprint(w, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns">`+body+`</d:multistatus>`)
}

func clean(p, prefix string) string { return path.Clean("/" + strings.TrimPrefix(p, prefix)) }

func destination(r *http.Request) string {
	u, err := url.Parse(r.Header.Get("Destination"))
	if err != nil {
		return ""
	}
	return clean(u.Path, filesPrefix)
}

func rename(src, dst string) {
	for k, n := range files {
		if k == src || strings.HasPrefix(k, src+"/") {
			delete(files, k)
			files[dst+strings.TrimPrefix(k, src)] = n
		}
	}
}

// stall 模拟等待 Telegram：DELAY 秒后才响应，BEAT>0 时每隔 BEAT 秒发一次 102。
func stall(w http.ResponseWriter) {
	delay, _ := strconv.Atoi(os.Getenv("DELAY"))
	beat, _ := strconv.Atoi(os.Getenv("BEAT"))
	for i := 1; i <= delay; i++ {
		time.Sleep(time.Second)
		if beat > 0 && i%beat == 0 {
			w.WriteHeader(http.StatusProcessing)
		}
	}
}

func handleUploads(w http.ResponseWriter, r *http.Request) int {
	rel := strings.Trim(clean(r.URL.Path, uploadsPrefix), "/")
	id, name, _ := strings.Cut(rel, "/")
	switch r.Method {
	case "MKCOL":
		uploads[id] = map[string][]byte{}
		return 201
	case "DELETE":
		if name != "" {
			delete(uploads[id], name)
			return 204
		}
		if uploads[id] == nil {
			return 404
		}
		delete(uploads, id)
		return 204
	case "PUT":
		if uploads[id] == nil {
			return 409
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return 400
		}
		if n, _ := strconv.Atoi(os.Getenv("FAIL_CHUNK")); n > 0 && len(uploads[id])+1 == n && !failed[id] {
			failed[id] = true
			return 500
		}
		if n, _ := strconv.Atoi(os.Getenv("BUSY_CHUNK")); busy[name] < n {
			busy[name]++
			stall(w)
			return 503
		}
		uploads[id][name] = b
		stall(w)
		return 201
	case "MOVE":
		parts := uploads[id]
		if parts == nil || name != ".file" {
			return 404
		}
		if n, _ := strconv.Atoi(os.Getenv("LOCK_MOVES")); locked[id] < n {
			locked[id]++
			return 423
		}
		if c, _ := strconv.Atoi(os.Getenv("LOSE")); c > 0 {
			delete(uploads, id)
			return c
		}
		var names []string
		for k := range parts {
			names = append(names, k)
		}
		sort.Strings(names)
		var all []byte
		for _, k := range names {
			all = append(all, parts[k]...)
		}
		files[destination(r)] = newFile(all, r)
		delete(uploads, id)
		w.Header().Set("X-OC-Mtime", "accepted")
		return 201
	}
	return 405
}

func handleFiles(w http.ResponseWriter, r *http.Request) int {
	p := clean(r.URL.Path, filesPrefix)
	n := files[p]
	switch r.Method {
	case "PROPFIND":
		if n == nil {
			return 404
		}
		body := props(p, n)
		if n.dir && r.Header.Get("Depth") != "0" {
			for k, c := range files {
				if k != "/" && path.Dir(k) == p {
					body += props(k, c)
				}
			}
		}
		multistatus(w, body)
		return 0
	case "PROPPATCH":
		if n == nil {
			return 404
		}
		var v struct {
			M string `xml:"set>prop>lastmodified"`
		}
		_ = xml.NewDecoder(r.Body).Decode(&v)
		if t, err := strconv.ParseInt(v.M, 10, 64); err == nil {
			n.mtime = time.Unix(t, 0)
		}
		multistatus(w, `<d:response><d:href>`+r.URL.EscapedPath()+`</d:href><d:propstat><d:prop><d:lastmodified/></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
		return 0
	case "MKCOL":
		if n != nil {
			return 405
		}
		files[p] = &node{dir: true, mtime: time.Now()}
		return 201
	case "PUT":
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return 400
		}
		if f := os.Getenv("FAIL_PUT"); f != "" && n != nil && strings.Contains(p, f) {
			if c, _ := strconv.Atoi(os.Getenv("FAIL_PUT_CODE")); c > 0 {
				return c
			}
			return 500
		}
		files[p] = newFile(b, r)
		w.Header().Set("X-OC-Mtime", "accepted")
		return 201
	case "DELETE":
		if n == nil {
			return 404
		}
		for k := range files {
			if k == p || strings.HasPrefix(k, p+"/") {
				delete(files, k)
			}
		}
		return 204
	case "MOVE":
		if n == nil {
			return 404
		}
		rename(p, destination(r))
		return 201
	case "GET", "HEAD":
		if n == nil || n.dir {
			return 404
		}
		http.ServeContent(w, r, "", n.mtime, strings.NewReader(string(n.data)))
		return 0
	}
	return 405
}

func main() {
	addr := "127.0.0.1:18080"
	log.SetFlags(log.Lmicroseconds)
	log.Println("PROTOTYPE 监听", addr)
	log.Fatal(http.ListenAndServe(addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		code := 404
		if strings.HasPrefix(r.URL.Path, uploadsPrefix) {
			code = handleUploads(w, r)
		} else if strings.HasPrefix(r.URL.Path, filesPrefix) {
			code = handleFiles(w, r)
		}
		extra := ""
		for _, h := range []string{"Range", "Depth", "Destination", "X-Oc-Mtime", "Content-Length"} {
			if v := r.Header.Get(h); v != "" {
				extra += " " + h + "=" + v
			}
		}
		if code != 0 {
			w.WriteHeader(code)
		}
		log.Printf("%-9s %s -> %d%s len=%d", r.Method, r.URL.Path, code, extra, r.ContentLength)
	})))
}
