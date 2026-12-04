// PROTOTYPE - 一次性验证代码，不是 gramDAV 的实现。
//
// 回答的问题：
//  1. Worker b 能否下载 Worker a 上传的切片（包括隔一段时间之后）
//  2. gotd 能否边接收边上传大小未知的切片（整除和不整除 512 KiB 两种情况）
//  3. Range 读取的首块延迟和顺序速度
//  5. 不同切片大小的上传耗时
//
// 会话和状态都在 prototype/.local/，会话等同于账号的完整访问权，用完请运行 cleanup。
package main

import (
	"bufio"
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"golang.org/x/term"
)

const (
	dir = ".local"
	mib = 1 << 20
)

type upload struct {
	MsgID int
	Size  int64
	At    time.Time
	// b 第一次读取时拿到的引用，用来观察 file_reference 多久过期
	RefAt time.Time
	Ref   []byte
	DocID int64
	Hash  int64
	DC    int
	// 第二版 read 读过的 1 MiB 块序号。第一版读过 0–63 号块和 5 个没有记录的随机块。
	Seen []int64
}

type state struct {
	ChannelID int64
	HashA     int64
	HashB     int64
	Uploads   []upload
}

func statePath() string { return filepath.Join(dir, "state.json") }

func load() (s state) {
	b, err := os.ReadFile(statePath())
	if err == nil {
		must(json.Unmarshal(b, &s))
	}
	return
}

func (s state) save() {
	b, err := json.MarshalIndent(s, "", "  ")
	must(err)
	must(os.WriteFile(statePath(), b, 0o600))
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "失败:", err)
		os.Exit(1)
	}
}

// ---- 可按偏移重现的伪随机内容，便于校验任意区间 ----

func keystream(off int64) io.Reader {
	block, err := aes.NewCipher([]byte("gramdav-proto-16"))
	must(err)
	iv := make([]byte, 16)
	binary.BigEndian.PutUint64(iv[8:], uint64(off/16))
	r := cipher.StreamReader{S: cipher.NewCTR(block, iv), R: zero{}}
	_, err = io.CopyN(io.Discard, r, off%16)
	must(err)
	return r
}

type zero struct{}

func (zero) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// onlyReader 去掉 Seek 等能力，确保 gotd 只能顺序读。
type onlyReader struct{ io.Reader }

// ---- 登录 ----

type terminal struct{ in *bufio.Reader }

func (t terminal) ask(q string) (string, error) {
	fmt.Print(q)
	s, err := t.in.ReadString('\n')
	return strings.TrimSpace(s), err
}
func (t terminal) Phone(context.Context) (string, error) {
	return t.ask("手机号（含国家码）: ")
}
func (t terminal) Code(context.Context, *tg.AuthSentCode) (string, error) {
	return t.ask("验证码: ")
}
func (t terminal) Password(context.Context) (string, error) {
	fmt.Print("两步验证密码（不显示）: ")
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println()
	return string(b), err
}
func (terminal) AcceptTermsOfService(context.Context, tg.HelpTermsOfService) error {
	return errors.New("该手机号尚未注册 Telegram，原型不注册新账号")
}
func (terminal) SignUp(context.Context) (auth.UserInfo, error) {
	return auth.UserInfo{}, errors.New("原型不注册新账号")
}

// newClient 建立 Worker 的客户端。filePool 为 0 时用 gotd 默认的每个 DC 4 条下载连接。
func newClient(name string, filePool int64) *telegram.Client {
	id, err := strconv.Atoi(os.Getenv("TG_API_ID"))
	if err != nil || os.Getenv("TG_API_HASH") == "" {
		must(errors.New("请先设置环境变量 TG_API_ID 和 TG_API_HASH（来自 my.telegram.org）"))
	}
	return telegram.NewClient(id, os.Getenv("TG_API_HASH"), telegram.Options{
		SessionStorage: &session.FileStorage{Path: filepath.Join(dir, name+".session")},
		NoUpdates:      true,
		Middlewares:    []telegram.Middleware{telegram.MiddlewareFunc(floodLog)},
		FilePoolSize:   filePool,
	})
}

func authorized(ctx context.Context, c *telegram.Client, name string) error {
	st, err := c.Auth().Status(ctx)
	if err == nil && !st.Authorized {
		err = fmt.Errorf("Worker %s 未登录，先运行: go run ./tgspike login %s", name, name)
	}
	return err
}

func run(ctx context.Context, name string, f func(ctx context.Context, c *telegram.Client, api *tg.Client) error) {
	c := newClient(name, 0)
	must(c.Run(ctx, func(ctx context.Context) error {
		if len(os.Args) > 1 && os.Args[1] == "login" {
			flow := auth.NewFlow(terminal{bufio.NewReader(os.Stdin)}, auth.SendCodeOptions{})
			if err := c.Auth().IfNecessary(ctx, flow); err != nil {
				return err
			}
		}
		if err := authorized(ctx, c, name); err != nil {
			return err
		}
		return f(ctx, c, c.API())
	}))
}

// getDoc 以某个 Worker 的身份重新获取消息里的文档，得到该 Worker 可用的 access_hash 和新的 file_reference。
func getDoc(ctx context.Context, api *tg.Client, channel, hash int64, msgID int) (*tg.Document, error) {
	res, err := api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
		Channel: &tg.InputChannel{ChannelID: channel, AccessHash: hash},
		ID:      []tg.InputMessageClass{&tg.InputMessageID{ID: msgID}}})
	if err != nil {
		return nil, err
	}
	if ms, ok := res.(*tg.MessagesChannelMessages); ok && len(ms.Messages) > 0 {
		if m, ok := ms.Messages[0].(*tg.Message); ok {
			if md, ok := m.Media.(*tg.MessageMediaDocument); ok {
				if doc, ok := md.Document.(*tg.Document); ok {
					return doc, nil
				}
			}
		}
	}
	return nil, fmt.Errorf("取不到消息 %d 的文档", msgID)
}

// floodLog 遇到 FLOOD_WAIT 或 FLOOD_PREMIUM_WAIT 时打印出来，等待后重试，
// 这样读数里能分辨限流和网络慢。
func floodLog(next tg.Invoker) telegram.InvokeFunc {
	return func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
		for {
			err := next.Invoke(ctx, in, out)
			d, ok := tgerr.AsFloodWait(err)
			if !ok {
				return err
			}
			fmt.Printf("\n[限流] %v，等待 %s 后重试\n", err, d)
			select {
			case <-time.After(d + time.Second):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

func channelOf(u tg.UpdatesClass) (*tg.Channel, error) {
	if up, ok := u.(*tg.Updates); ok {
		for _, ch := range up.Chats {
			if c, ok := ch.(*tg.Channel); ok {
				return c, nil
			}
		}
	}
	return nil, fmt.Errorf("响应中没有频道: %T", u)
}

func randID() int64 {
	n, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	must(err)
	return n.Int64()
}

// ---- 命令 ----

func limits(ctx context.Context, name string) {
	run(ctx, name, func(ctx context.Context, c *telegram.Client, api *tg.Client) error {
		self, err := c.Self(ctx)
		if err != nil {
			return err
		}
		fmt.Printf("Worker %s: premium=%v 所在 DC=%d\n", name, self.Premium, c.Config().ThisDC)
		cfg, err := api.HelpGetAppConfig(ctx, 0)
		if err != nil {
			return err
		}
		if ac, ok := cfg.(*tg.HelpAppConfig); ok {
			if o, ok := ac.Config.(*tg.JSONObject); ok {
				for _, kv := range o.Value {
					n, ok := kv.Value.(*tg.JSONNumber)
					switch {
					case !ok || !strings.HasPrefix(kv.Key, "upload_"):
					case strings.HasPrefix(kv.Key, "upload_max_fileparts"):
						fmt.Printf("  %s = %.0f 段 = %.0f MiB\n", kv.Key, n.Value, n.Value/2)
					default:
						fmt.Printf("  %s = %v\n", kv.Key, n.Value)
					}
				}
			}
		}
		return nil
	})
}

func setup(ctx context.Context) {
	s := load()
	if s.ChannelID != 0 {
		fmt.Println("频道已存在，跳过。要重来请先运行 cleanup")
		return
	}
	var link string
	run(ctx, "a", func(ctx context.Context, c *telegram.Client, api *tg.Client) error {
		u, err := api.ChannelsCreateChannel(ctx, &tg.ChannelsCreateChannelRequest{Broadcast: true, Title: "PROTOTYPE wipe me", About: "throwaway"})
		if err != nil {
			return err
		}
		ch, err := channelOf(u)
		if err != nil {
			return err
		}
		s.ChannelID, s.HashA = ch.ID, ch.AccessHash
		s.save()
		inv, err := api.MessagesExportChatInvite(ctx, &tg.MessagesExportChatInviteRequest{
			Peer: &tg.InputPeerChannel{ChannelID: ch.ID, AccessHash: ch.AccessHash}})
		if err != nil {
			return err
		}
		e, ok := inv.(*tg.ChatInviteExported)
		if !ok {
			return fmt.Errorf("意外的邀请类型 %T", inv)
		}
		link = e.Link
		return nil
	})
	var idB int64
	run(ctx, "b", func(ctx context.Context, c *telegram.Client, api *tg.Client) error {
		self, err := c.Self(ctx)
		if err != nil {
			return err
		}
		idB = self.ID
		hash := link[strings.LastIndexAny(link, "/+")+1:]
		u, err := api.MessagesImportChatInvite(ctx, hash)
		if err != nil {
			return err
		}
		var ch *tg.Channel
		if r, ok := any(u).(*tg.MessagesChatInviteJoinResultOk); ok {
			ch, err = channelOf(r.Updates)
		} else if up, ok := any(u).(tg.UpdatesClass); ok {
			ch, err = channelOf(up)
		} else {
			err = fmt.Errorf("意外的加入结果 %T", u)
		}
		if err != nil {
			return err
		}
		s.HashB = ch.AccessHash
		s.save()
		return nil
	})
	run(ctx, "a", func(ctx context.Context, c *telegram.Client, api *tg.Client) error {
		in := &tg.InputChannel{ChannelID: s.ChannelID, AccessHash: s.HashA}
		p, err := api.ChannelsGetParticipants(ctx, &tg.ChannelsGetParticipantsRequest{Channel: in, Filter: &tg.ChannelParticipantsRecent{}, Limit: 50})
		if err != nil {
			return err
		}
		ps, ok := p.(*tg.ChannelsChannelParticipants)
		if !ok {
			return fmt.Errorf("意外的成员列表 %T", p)
		}
		for _, uc := range ps.Users {
			if u, ok := uc.(*tg.User); ok && u.ID == idB {
				_, err = api.ChannelsEditAdmin(ctx, &tg.ChannelsEditAdminRequest{Channel: in,
					UserID:      &tg.InputUser{UserID: u.ID, AccessHash: u.AccessHash},
					AdminRights: tg.ChatAdminRights{PostMessages: true, EditMessages: true, DeleteMessages: true, InviteUsers: true}})
				return err
			}
		}
		return errors.New("频道里找不到 Worker b")
	})
	fmt.Printf("频道已建好，a 创建、b 为管理员。access_hash 相同=%v（预期为 false）\n", s.HashA == s.HashB)
}

func doUpload(ctx context.Context, size int64) {
	s := load()
	run(ctx, "a", func(ctx context.Context, c *telegram.Client, api *tg.Client) error {
		fmt.Printf("上传 %d 字节，整除 512 KiB=%v，对 gotd 声明大小未知\n", size, size%(512<<10) == 0)
		start := time.Now()
		f, err := uploader.NewUploader(api).Upload(ctx, uploader.NewUpload("proto.bin", onlyReader{io.LimitReader(keystream(0), size)}, -1))
		if err != nil {
			return err
		}
		up := time.Since(start)
		u, err := api.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{
			Peer:     &tg.InputPeerChannel{ChannelID: s.ChannelID, AccessHash: s.HashA},
			RandomID: randID(),
			Media: &tg.InputMediaUploadedDocument{ForceFile: true, File: f, MimeType: "application/octet-stream",
				Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "proto.bin"}}},
		})
		if err != nil {
			return fmt.Errorf("sendMedia: %w", err)
		}
		msgID := 0
		if ups, ok := u.(*tg.Updates); ok {
			for _, x := range ups.Updates {
				if m, ok := x.(*tg.UpdateNewChannelMessage); ok {
					msgID = m.Message.GetID()
				}
			}
		}
		if msgID == 0 {
			return fmt.Errorf("响应中没有消息 ID: %T", u)
		}
		s.Uploads = append(s.Uploads, upload{MsgID: msgID, Size: size, At: time.Now()})
		s.save()
		fmt.Printf("成功：消息 %d，上传 %.1fs（%.1f MiB/s），提交 %.1fs\n", msgID, up.Seconds(), float64(size)/mib/up.Seconds(), time.Since(start).Seconds()-up.Seconds())
		return nil
	})
}

func block(ctx context.Context, api *tg.Client, loc *tg.InputDocumentFileLocation, off int64, limit int) ([]byte, error) {
	f, err := api.UploadGetFile(ctx, &tg.UploadGetFileRequest{Location: loc, Offset: off, Limit: limit})
	if err != nil {
		return nil, err
	}
	uf, ok := f.(*tg.UploadFile)
	if !ok {
		return nil, fmt.Errorf("意外的文件响应 %T", f)
	}
	return uf.Bytes, nil
}

func check(b []byte, off int64) error {
	want := make([]byte, len(b))
	_, err := io.ReadFull(keystream(off), want)
	if err == nil && string(want) != string(b) {
		err = fmt.Errorf("偏移 %d 处内容不一致", off)
	}
	return err
}

// fetch 读取一段并校验内容。
func fetch(ctx context.Context, api *tg.Client, loc *tg.InputDocumentFileLocation, off int64, limit int) error {
	b, err := block(ctx, api, loc, off, limit)
	if err == nil && len(b) == 0 {
		err = fmt.Errorf("偏移 %d 处返回空数据", off)
	}
	if err == nil {
		err = check(b, off)
	}
	return err
}

func (u *upload) seen() map[int64]bool {
	m := map[int64]bool{}
	for _, b := range u.Seen {
		m[b] = true
	}
	return m
}

// fresh 从 64 号块之后挑 n 个没读过的块。
func (u *upload) fresh(blocks int64, n int) []int64 {
	if blocks <= 64 {
		return nil
	}
	seen := u.seen()
	var out []int64
	for try := 0; try < 200 && len(out) < n; try++ {
		r, err := rand.Int(rand.Reader, big.NewInt(blocks-64))
		must(err)
		if b := 64 + r.Int64(); !seen[b] {
			seen[b] = true
			out = append(out, b)
		}
	}
	return out
}

// freshRun 从 64 号块之后找连续 n 个没读过的块，返回第一个块的序号。
func (u *upload) freshRun(blocks, n int64) (int64, bool) {
	if blocks-64 < n {
		return 0, false
	}
	seen := u.seen()
	for try := 0; try < 200; try++ {
		r, err := rand.Int(rand.Reader, big.NewInt(blocks-64-n+1))
		must(err)
		s, ok := 64+r.Int64(), true
		for b := s; b < s+n && ok; b++ {
			ok = !seen[b]
		}
		if ok {
			return s, true
		}
	}
	return 0, false
}

// addrs 数出配置里该 DC 的 media-only 地址和普通地址。FileDC 有 media-only 地址时优先用它。
func addrs(c *telegram.Client, dc int) (media, regular int) {
	for _, o := range c.Config().DCOptions {
		if o.ID != dc || o.CDN {
			continue
		}
		if o.MediaOnly {
			media++
		} else {
			regular++
		}
	}
	return
}

func pct(d []time.Duration, p int) int64 {
	s := slices.Clone(d)
	slices.Sort(s)
	return s[(len(s)-1)*p/100].Milliseconds()
}

func read(ctx context.Context) {
	s := load()
	if len(s.Uploads) == 0 {
		must(errors.New("还没有上传任何内容"))
	}
	run(ctx, "b", func(ctx context.Context, c *telegram.Client, api *tg.Client) error {
		for i := range s.Uploads {
			u := &s.Uploads[i]
			fmt.Printf("\n== 消息 %d，%d 字节，上传于 %s 前 ==\n", u.MsgID, u.Size, time.Since(u.At).Round(time.Second))
			if len(u.Ref) > 0 {
				inv, err := c.FileDC(ctx, u.DC)
				if err != nil {
					return err
				}
				_, err = block(ctx, tg.NewClient(inv), &tg.InputDocumentFileLocation{ID: u.DocID, AccessHash: u.Hash, FileReference: u.Ref}, 0, mib)
				fmt.Printf("旧 file_reference（%s 前取得）: 错误=%v\n", time.Since(u.RefAt).Round(time.Second), err)
			}
			doc, err := getDoc(ctx, api, s.ChannelID, s.HashB, u.MsgID)
			if err != nil {
				return err
			}
			media, regular := addrs(c, doc.DCID)
			fmt.Printf("b 取到文档：DC=%d（该 DC 有 media-only 地址 %d 个、普通地址 %d 个）大小一致=%v\n", doc.DCID, media, regular, doc.Size == u.Size)
			if len(u.Ref) == 0 {
				u.Ref, u.RefAt, u.DocID, u.Hash, u.DC = doc.FileReference, time.Now(), doc.ID, doc.AccessHash, doc.DCID
			}
			loc := &tg.InputDocumentFileLocation{ID: doc.ID, AccessHash: doc.AccessHash, FileReference: doc.FileReference}
			inv, err := c.FileDC(ctx, doc.DCID)
			if err != nil {
				return err
			}
			fapi := tg.NewClient(inv)
			blocks := u.Size / mib

			// 冷块探测：区分“服务端取数据慢”（4 KiB 就慢）和“传输慢”（4 KiB 快、1 MiB 慢）
			if cold := u.fresh(blocks, 6); len(cold) == 0 {
				fmt.Println("没有未读过的块，跳过冷块探测")
			} else {
				fmt.Println("未读过的块，依次读 4 KiB、1 MiB、同一 1 MiB 再读一次（毫秒）:")
				for _, b := range cold {
					var ms [3]int64
					for j, lim := range []int{4 << 10, mib, mib} {
						t := time.Now()
						if err := fetch(ctx, fapi, loc, b*mib, lim); err != nil {
							return err
						}
						ms[j] = time.Since(t).Milliseconds()
					}
					u.Seen = append(u.Seen, b)
					fmt.Printf("  块 %d: %d / %d / %d\n", b, ms[0], ms[1], ms[2])
				}
			}

			// 并发读一段没读过的区域，看单块延迟是整体变慢还是个别请求变慢
			for _, par := range []int{4, 8} {
				start, ok := u.freshRun(blocks, 32)
				if !ok {
					fmt.Printf("并发 %d：没有连续 32 MiB 的未读区域，跳过\n", par)
					continue
				}
				offs := make([]int64, 32)
				for k := range offs {
					offs[k] = (start + int64(k)) * mib
					u.Seen = append(u.Seen, start+int64(k))
				}
				t := time.Now()
				lat, err := parallel(ctx, fapi, loc, offs, par)
				if err != nil {
					return err
				}
				fmt.Printf("并发 %d 读 32 MiB 未读区域: %.1f MiB/s，单块延迟 p50 %dms、p90 %dms、最大 %dms\n",
					par, 32/time.Since(t).Seconds(), pct(lat, 50), pct(lat, 90), pct(lat, 100))
			}
			s.save()
		}
		return nil
	})
}

func parallel(ctx context.Context, api *tg.Client, loc *tg.InputDocumentFileLocation, offs []int64, par int) ([]time.Duration, error) {
	jobs := make(chan int64)
	errs := make(chan error, par)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		lat []time.Duration
	)
	for range par {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for off := range jobs {
				t := time.Now()
				if err := fetch(ctx, api, loc, off, mib); err != nil {
					errs <- err
					cancel()
					return
				}
				mu.Lock()
				lat = append(lat, time.Since(t))
				mu.Unlock()
			}
		}()
	}
loop:
	for _, off := range offs {
		select {
		case jobs <- off:
		case <-ctx.Done():
			break loop
		}
	}
	close(jobs)
	wg.Wait()
	select {
	case err := <-errs:
		return nil, err
	default:
		return lat, ctx.Err()
	}
}

func cleanup(ctx context.Context) {
	s := load()
	if s.ChannelID != 0 {
		run(ctx, "a", func(ctx context.Context, c *telegram.Client, api *tg.Client) error {
			_, err := api.ChannelsDeleteChannel(ctx, &tg.InputChannel{ChannelID: s.ChannelID, AccessHash: s.HashA})
			return err
		})
	}
	for _, n := range []string{"a", "b"} {
		if _, err := os.Stat(filepath.Join(dir, n+".session")); err != nil {
			continue
		}
		run(ctx, n, func(ctx context.Context, c *telegram.Client, api *tg.Client) error {
			_, err := api.AuthLogOut(ctx)
			return err
		})
		must(os.Remove(filepath.Join(dir, n+".session")))
	}
	_ = os.Remove(statePath())
	fmt.Println("已删除测试频道，两个会话都已登出")
}

// ref 只测 b 第一次读取时保存的 file_reference 是否仍可用。保存的引用不更新，以便之后继续观察。
func ref(ctx context.Context) {
	s := load()
	run(ctx, "b", func(ctx context.Context, c *telegram.Client, api *tg.Client) error {
		for _, u := range s.Uploads {
			if len(u.Ref) == 0 {
				continue
			}
			inv, err := c.FileDC(ctx, u.DC)
			if err != nil {
				return err
			}
			fapi := tg.NewClient(inv)
			err = fetch(ctx, fapi, &tg.InputDocumentFileLocation{ID: u.DocID, AccessHash: u.Hash, FileReference: u.Ref}, 0, 4<<10)
			fmt.Printf("消息 %d：旧 file_reference（%s 前取得）错误=%v\n", u.MsgID, time.Since(u.RefAt).Round(time.Minute), err)
			if err != nil {
				doc, err := getDoc(ctx, api, s.ChannelID, s.HashB, u.MsgID)
				if err != nil {
					return err
				}
				err = fetch(ctx, fapi, &tg.InputDocumentFileLocation{ID: doc.ID, AccessHash: doc.AccessHash, FileReference: doc.FileReference}, 0, 4<<10)
				fmt.Printf("  重新获取消息后再读：错误=%v\n", err)
			}
		}
		return nil
	})
}

// ---- bench：限速按账号算，还是这台机器共用一个瓶颈 ----

const (
	benchPar   = 8
	benchFor   = 90 * time.Second
	benchWin   = 10 * time.Second
	benchSkip  = 3 // 前 30 秒可能有突发额度，稳定速度只算之后的窗口
	benchLabel = "每个账号 8 条下载连接、并发 8"
)

type cursor struct {
	mu         sync.Mutex
	next, step int64
	blocks     int64
}

// take 返回下一个块序号，读到文件末尾后绕回。重读不比首读快（第二轮已验证），所以绕回不影响结果。
func (c *cursor) take() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	b := c.next
	c.next = ((c.next+c.step)%c.blocks + c.blocks) % c.blocks
	return b
}

type reader struct {
	name string
	api  *tg.Client
	loc  *tg.InputDocumentFileLocation
	cur  *cursor
}

type sample struct{ at, lat time.Duration }

func phase(ctx context.Context, rs []reader) ([][]sample, error) {
	start := time.Now()
	deadline := start.Add(benchFor)
	out := make([][]sample, len(rs))
	errs := make(chan error, len(rs)*benchPar)
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	for i, r := range rs {
		for range benchPar {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for time.Now().Before(deadline) && ctx.Err() == nil {
					t := time.Now()
					if err := fetch(ctx, r.api, r.loc, r.cur.take()*mib, mib); err != nil {
						errs <- err
						return
					}
					mu.Lock()
					out[i] = append(out[i], sample{at: time.Since(start), lat: time.Since(t)})
					mu.Unlock()
				}
			}()
		}
	}
	wg.Wait()
	select {
	case err := <-errs:
		return nil, err
	default:
		return out, ctx.Err()
	}
}

// report 打印一个账号每 10 秒读到的 MiB，返回 30 秒之后的稳定速度。
func report(name string, ss []sample) float64 {
	n := int(benchFor / benchWin)
	counts := make([]int, n+1)
	var lat []time.Duration
	for _, s := range ss {
		counts[min(int(s.at/benchWin), n)]++
		lat = append(lat, s.lat)
	}
	steady := 0
	for _, c := range counts[benchSkip:n] {
		steady += c
	}
	rate := float64(steady) / (float64(n-benchSkip) * benchWin.Seconds())
	fmt.Printf("%s 每 10 秒读到的 MiB:", name)
	for _, c := range counts[:n] {
		fmt.Printf(" %d", c)
	}
	fmt.Printf("（截止后才完成 %d）\n", counts[n])
	if len(lat) > 0 {
		fmt.Printf("  30 秒后稳定速度 %.1f MiB/s，单块延迟 p50 %dms、p90 %dms、最大 %dms\n", rate, pct(lat, 50), pct(lat, 90), pct(lat, 100))
	}
	return rate
}

func bench(ctx context.Context) {
	s := load()
	if len(s.Uploads) == 0 {
		must(errors.New("还没有上传任何内容"))
	}
	u := slices.MaxFunc(s.Uploads, func(x, y upload) int { return cmp.Compare(x.Size, y.Size) })
	blocks := u.Size / mib
	hashes := map[string]int64{"a": s.HashA, "b": s.HashB}

	ready := make(chan reader)
	done := make(chan struct{})
	var wg sync.WaitGroup
	for _, name := range []string{"a", "b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := newClient(name, benchPar)
			must(c.Run(ctx, func(ctx context.Context) error {
				if err := authorized(ctx, c, name); err != nil {
					return err
				}
				doc, err := getDoc(ctx, c.API(), s.ChannelID, hashes[name], u.MsgID)
				if err != nil {
					return err
				}
				inv, err := c.FileDC(ctx, doc.DCID)
				if err != nil {
					return err
				}
				// b 从头往后读，a 从尾往前读，互不重叠
				cur := &cursor{blocks: blocks, step: 1}
				if name == "a" {
					cur.next, cur.step = blocks-1, -1
				}
				ready <- reader{name, tg.NewClient(inv), &tg.InputDocumentFileLocation{ID: doc.ID, AccessHash: doc.AccessHash, FileReference: doc.FileReference}, cur}
				select {
				case <-done:
				case <-ctx.Done():
				}
				return nil
			}))
		}()
	}
	rs := map[string]reader{}
	for range 2 {
		r := <-ready
		rs[r.name] = r
	}

	fmt.Printf("读取消息 %d（%d MiB），%s，每轮 %s\n", u.MsgID, blocks, benchLabel, benchFor)
	for _, p := range [][]string{{"b"}, {"a"}, {"a", "b"}} {
		fmt.Printf("\n== %s ==\n", strings.Join(p, " 和 ")+map[bool]string{true: " 单独", false: " 同时"}[len(p) == 1])
		var sel []reader
		for _, n := range p {
			sel = append(sel, rs[n])
		}
		res, err := phase(ctx, sel)
		must(err)
		total := 0.0
		for i, r := range sel {
			total += report(r.name, res[i])
		}
		if len(sel) > 1 {
			fmt.Printf("合计稳定速度 %.1f MiB/s\n", total)
		}
	}
	close(done)
	wg.Wait()
}

const usage = `PROTOTYPE 用法（在 prototype/ 目录运行）:
  go run ./tgspike login a|b          登录测试账号
  go run ./tgspike limits a|b         查看该账号的上传上限
  go run ./tgspike setup              a 创建测试频道，b 加入并成为管理员
  go run ./tgspike upload MiB [字节]  a 上传 MiB + 字节
  go run ./tgspike read               b 读取全部上传：未读块的冷读延迟、并发速度
  go run ./tgspike ref                b 测第一次读取时保存的 file_reference 是否仍可用
  go run ./tgspike bench              a、b 先各自单独读，再同时读，各 90 秒，比较稳定速度
  go run ./tgspike cleanup            删除测试频道并登出两个账号`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	arg := func(i int) string {
		if len(os.Args) > i {
			return os.Args[i]
		}
		return ""
	}
	if _, err := os.Stat(dir); err != nil {
		must(errors.New("请在 prototype/ 目录下运行"))
	}
	worker := arg(2) == "a" || arg(2) == "b"
	switch cmd := arg(1); {
	case cmd == "login" && worker, cmd == "limits" && worker:
		limits(ctx, arg(2))
	case cmd == "setup":
		setup(ctx)
	case cmd == "upload" && arg(2) != "":
		m, err := strconv.ParseInt(arg(2), 10, 64)
		must(err)
		var extra int64
		if arg(3) != "" {
			extra, err = strconv.ParseInt(arg(3), 10, 64)
			must(err)
		}
		doUpload(ctx, m*mib+extra)
	case cmd == "read":
		read(ctx)
	case cmd == "ref":
		ref(ctx)
	case cmd == "bench":
		bench(ctx)
	case cmd == "cleanup":
		cleanup(ctx)
	default:
		fmt.Println(usage)
	}
}
