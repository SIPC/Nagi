package release

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/SIPC/nagi/internal/pkg/i18n"
)

// downloadURLFile 记着安装时用 --download-url 指定的镜像地址（节点在 <节点目录>/identity/ 下，面板在 <面板数据目录>/ 下），
// 一键升级也从这里下载；没有时从 GitHub Release 下载。
const downloadURLFile = "download-url"

// githubProxyFile 记着上一次下载 nagi 时用上的 GitHub 加速代理（地址前缀，例如 https://ghfast.top/），
// 和 download-url 在同一个目录。安装脚本在中国大陆网络经代理下载时写入；一键升级时先经它下载，
// 换了地址才下载成功时改成那一个，直接从 GitHub 下载成功时删掉（见 Sources、remember）。
const githubProxyFile = "github-proxy"

// BaseFor 返回 dir 对应的安装下载某个版本时首先用的地址（见 Sources）：安装时指定了镜像就用镜像，
// 记着加速代理就经代理下载 GitHub Release，否则直接从 GitHub 下载。
func BaseFor(dir, version string) string {
	return Sources(dir, version)[0].Base
}

// ProxyFor 返回 dir 对应的安装记着的 GitHub 加速代理，没有时为空。
func ProxyFor(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, githubProxyFile))
	if err != nil {
		return ""
	}
	p := strings.TrimSpace(string(b))
	if !strings.HasPrefix(p, "https://") {
		return ""
	}
	if !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return p
}

// unusable 表示下载到的文件不能用：在这台机器上运行不了，或者不是要求的版本。
type unusable struct{ error }

func (u unusable) Unwrap() error { return u.error }

// IsUnusable 判断 Install 失败的原因是不是下载到的文件不能用（而不是下载失败）。
func IsUnusable(err error) bool {
	var u unusable
	return errors.As(err, &u)
}

// Install 下载 want 版本的 nagi（依次尝试 Sources(dir, want) 里的地址），按 SHA256SUMS 核对，试运行确认能用、
// 版本对得上，替换当前的可执行文件，返回它的路径和用上的地址。之后用 Reexec 原地重启。
func Install(ctx context.Context, dir, want string, log *slog.Logger) (string, Source, error) {
	p, err := Prepare(ctx, dir, want, log)
	if err != nil {
		return "", Source{}, err
	}
	exe, err := p.Commit()
	return exe, p.Source, err
}

// Prepared 是下载好、核对过的新版本，还没有替换。
type Prepared struct {
	exe, tmp string
	// Source 是下载用上的地址。
	Source Source
}

// Prepare 做 Install 替换之前的部分：依次尝试 Sources(dir, want) 里的地址下载、核对、试运行，
// 成功后记下用上的地址（见 remember）。之后用 Commit 替换，或者 Discard 放弃。
func Prepare(ctx context.Context, dir, want string, log *slog.Logger) (*Prepared, error) {
	if log == nil {
		log = slog.Default()
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return nil, err
	}
	p := &Prepared{exe: exe, tmp: exe + ".new"}
	src, err := fetchFirst(ctx, Sources(dir, want), p.tmp, func(s Source) error { return p.check(ctx, s.Base, want) }, log)
	if err != nil {
		p.Discard()
		return nil, err
	}
	p.Source = src
	if err := remember(dir, src); err != nil {
		log.Warn("无法记下下载用的地址", "source", src.Name(), "err", err)
	}
	return p, nil
}

// check 试运行下载的新版本，确认能在本机运行、版本是 want。
func (p *Prepared) check(ctx context.Context, base, want string) error {
	vctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	out, err := exec.CommandContext(vctx, p.tmp, "version").Output()
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return unusable{i18n.Detail(i18n.New("新版本无法在此机器上运行"), err)}
	}
	version := strings.TrimSpace(string(out))
	if version != want {
		// 镜像地址不分版本，里面放的可能不是要求的版本。
		return unusable{i18n.Errorf("下载到的版本是 %s，不是 %s，请检查镜像地址 %s", version, want, base)}
	}
	return nil
}

// Commit 用新版本替换当前的可执行文件，返回它的路径。替换前把当前版本留成 <可执行文件>.old：
// 新版本试运行通过、正式启动却起不来时，节点用它换回去（RestorePrevious，见 agent/upgrade_guard.go）。
func (p *Prepared) Commit() (string, error) {
	if err := keepPrevious(p.exe); err != nil {
		p.Discard()
		return "", i18n.Detail(i18n.New("无法保留当前版本，已停止升级"), err)
	}
	if err := os.Rename(p.tmp, p.exe); err != nil {
		p.Discard()
		return "", err
	}
	return p.exe, nil
}

// keepPrevious 把 exe 留成 exe.old：同一个文件系统上用硬链接（替换后旧文件还在），不行时复制一份。
func keepPrevious(exe string) error {
	old := exe + ".old"
	_ = os.Remove(old)
	if os.Link(exe, old) == nil {
		return nil
	}
	src, err := os.Open(exe)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(old+".tmp", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		os.Remove(old + ".tmp")
		return err
	}
	if err := dst.Close(); err != nil {
		os.Remove(old + ".tmp")
		return err
	}
	return os.Rename(old+".tmp", old)
}

// RestorePrevious 换回 Commit 留下的上一个版本，返回可执行文件的路径，之后用 Reexec 重启。
func RestorePrevious() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return "", err
	}
	return exe, restorePrevious(exe)
}

func restorePrevious(exe string) error { return os.Rename(exe+".old", exe) }

// Discard 删掉下载的新版本。
func (p *Prepared) Discard() { os.Remove(p.tmp) }

// Download 从 base 下载 nagi-linux-<架构> 到 dst，并按同一地址下的 SHA256SUMS 核对。
func Download(ctx context.Context, base, dst string) error {
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	_, err := download(ctx, base, dst, "", nil)
	return err
}

// download 从 base 下载 nagi-linux-<架构> 到 dst，并按同一地址下的 SHA256SUMS 核对；pinned 不为空时
// SHA256SUMS 里的值还必须等于它（直接从 GitHub 拿到的值，见 fetchFirst）。返回 SHA256SUMS 里的值，下载文件失败时也返回。
// report 不为空时报告下载文件和核对的进度（见 Progress），SHA256SUMS 不报。
func download(ctx context.Context, base, dst, pinned string, report func(stage Stage, got, total int64)) (string, error) {
	name := binaryName()

	sums, err := fetch(ctx, base+"/SHA256SUMS", 64<<10, nil, nil)
	if err != nil {
		return "", err
	}
	want := Checksum(string(sums), name)
	if want == "" {
		return "", i18n.Errorf("SHA256SUMS 中没有 %s，请检查镜像地址", name)
	}
	if pinned != "" && want != pinned {
		return want, i18n.Errorf("%s 提供的 SHA256SUMS 和 GitHub 上的不一致，已跳过", hostOf(base))
	}

	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return want, err
	}
	h := sha256.New()
	var onRead func(got, total int64)
	var got, total int64
	if report != nil {
		onRead = func(n, size int64) {
			got, total = n, size
			report(StageDownload, n, size)
		}
	}
	// 大小有上限、写入时检查磁盘：恶意或被攻破的加速代理能给出正确的 SHA256SUMS（GitHub 上的值），
	// 二进制却是无穷的数据，要写完才比较校验值，不设限就会写满磁盘（v0.35.0#22）。
	_, err = fetch(ctx, base+"/"+name, maxBinary, &diskWriter{dir: filepath.Dir(dst), w: io.MultiWriter(f, h)}, onRead)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return want, err
	}
	if report != nil {
		// 校验值是边下载边算的，这里只是比较，很快；之后的试运行才要等一会儿。
		report(StageVerify, got, total)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return want, i18n.Errorf("下载的文件校验不一致（%s，应为 %s），请重试或检查镜像地址", got[:12], want[:min(12, len(want))])
	}
	return want, nil
}

// maxBinary 是下载的 nagi 可执行文件的大小上限。现在的发布文件约 100 MB（v0.35.0 的 linux-amd64），留足余量；
// 超过的不是正常的发布文件。发布文件接近上限时调大（旧版本按旧上限下载，升级到超过旧上限的版本会失败）。
// 测试时改小。
var maxBinary int64 = 256 << 20

// binaryName 是本机架构的发布文件名。
func binaryName() string { return "nagi-linux-" + runtime.GOARCH }

func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}

const (
	// connectTimeout 是连接（含 TLS 握手）的时间上限，连不上就换下一个地址。和安装脚本的 curl --connect-timeout 10 一样。
	connectTimeout = 10 * time.Second
	// headerTimeout 是发出请求后等响应头的时间上限。
	headerTimeout = 30 * time.Second
)

// 和安装脚本的 curl --speed-limit 1024 --speed-time 30 一样：连续 lowSpeedTime 内平均每秒不到 lowSpeedLimit 字节就放弃。
var (
	lowSpeedLimit = 1024
	lowSpeedTime  = 30 * time.Second
)

var errTooSlow = errors.New("download too slow")

// statusError 是服务器回的 HTTP 状态不是 200。文字和包着的错误一样（按语言显示时用它的译文）。
type statusError struct {
	code int
	error
}

func (e statusError) Unwrap() error { return e.error }

// transport 是下载用的连接：在 http.DefaultTransport 的基础上（照常用 HTTPS_PROXY 等环境变量）缩短连接和等响应头的时间。
var transport http.RoundTripper = func() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}).DialContext
	t.TLSHandshakeTimeout = connectTimeout
	t.ResponseHeaderTimeout = headerTimeout
	return t
}()

// fetch 下载 url：w 不为空时写进 w，否则读进内存返回（最多 limit 字节）。写进 w 时 limit 大于 0 就是大小上限：
// Content-Length 超过它时不下载，下载中超过它时停下，都返回错误。速度太慢时放弃（见 watchSpeed）。
// report 不为空时报告进度：收到响应头时报一次 0，之后最多每 progressInterval 报一次，下载完再报一次。
// total 是响应的 Content-Length，不知道时为 -1。
func fetch(ctx context.Context, url string, limit int64, w io.Writer, report func(got, total int64)) ([]byte, error) {
	name := path.Base(url)
	wctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var got, total atomic.Int64
	total.Store(-1)
	done := make(chan struct{})
	defer close(done)
	deadline, _ := ctx.Deadline()
	// 限速的参数在这里读好再交给 watchSpeed：它可能在 fetch 返回之后才开始运行（测试里会改这两个变量）。
	go watchSpeed(&got, &total, deadline, lowSpeedTime, lowSpeedLimit, done, func() { stop(errTooSlow) })

	req, err := http.NewRequestWithContext(wctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	unreachable := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(context.Cause(wctx), errTooSlow) {
			return i18n.Errorf("下载 %s 的速度过慢，已停止", name)
		}
		return i18n.Detail(i18n.Errorf("无法下载 %s，请检查网络或镜像地址", name), err)
	}
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		return nil, unreachable(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, statusError{resp.StatusCode, i18n.Errorf("无法下载 %s（HTTP %d），请检查镜像地址", name, resp.StatusCode)}
	}
	tooLarge := func() error {
		return i18n.Errorf("%s 超过 %d MiB，不是正常的发布文件，已停止下载", name, limit>>20)
	}
	if w != nil && limit > 0 && resp.ContentLength > limit {
		return nil, tooLarge()
	}
	total.Store(resp.ContentLength)
	body := &countingReader{r: resp.Body, n: &got}
	if report != nil {
		size := resp.ContentLength
		report(0, size)
		body.last = time.Now()
		body.report = func(n int64) { report(n, size) }
	}
	// 下载被取消（太慢或超时）时，读正文不一定报错，有时只是提前读到结尾。这时手里的内容不完整，
	// 不能当成服务器给的文件：否则会拿空的 SHA256SUMS 得出「没有这个文件」。长度对得上的不算。
	cut := func() bool {
		return context.Cause(wctx) != nil && got.Load() != resp.ContentLength
	}
	if w != nil {
		var r io.Reader = body
		if limit > 0 {
			r = io.LimitReader(body, limit+1) // 多读一个字节，才知道超没超
		}
		n, err := io.Copy(w, r)
		switch {
		case isLowDisk(err):
			return nil, err
		case err != nil:
			return nil, unreachable(err)
		case limit > 0 && n > limit:
			return nil, tooLarge()
		case cut():
			return nil, unreachable(context.Cause(wctx))
		}
		if report != nil {
			report(got.Load(), resp.ContentLength)
		}
		return nil, nil
	}
	b, err := io.ReadAll(io.LimitReader(body, limit))
	if err != nil {
		return nil, unreachable(err)
	}
	if cut() {
		return nil, unreachable(context.Cause(wctx))
	}
	return b, nil
}

// watchSpeed 每 lowSpeedTime 看一次下载了多少（got），两种情况调用 abort：
//   - 这段时间平均每秒不到 lowSpeedLimit 字节（卡住了）；
//   - 知道文件大小（total）和时间上限（deadline）时，按开始以来的平均速度在上限之前下载不完：
//     与其耗到超时，不如早点换下一个地址（例如中国大陆直连 GitHub，一直有数据但很慢）。
//
// done 关闭后退出。
func watchSpeed(got, total *atomic.Int64, deadline time.Time, lowSpeedTime time.Duration, lowSpeedLimit int, done <-chan struct{}, abort func()) {
	t := time.NewTicker(lowSpeedTime)
	defer t.Stop()
	start := time.Now()
	least := int64(float64(lowSpeedLimit) * lowSpeedTime.Seconds())
	var last int64
	for {
		select {
		case <-done:
			return
		case now := <-t.C:
			n := got.Load()
			if n-last < least {
				abort()
				return
			}
			last = n
			if size := total.Load(); n > 0 && size > n && !deadline.IsZero() {
				left := time.Duration(float64(now.Sub(start)) * float64(size-n) / float64(n))
				if now.Add(left).After(deadline) {
					abort()
					return
				}
			}
		}
	}
}

type countingReader struct {
	r io.Reader
	n *atomic.Int64
	// report 不为空时最多每 progressInterval 调用一次，传入读到的字节数；last 是上一次调用的时间。
	report func(int64)
	last   time.Time
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	got := c.n.Add(int64(n))
	if c.report != nil && n > 0 {
		if now := time.Now(); now.Sub(c.last) >= progressInterval {
			c.last = now
			c.report(got)
		}
	}
	return n, err
}

// latestURL 是最新发布版本的页面，GitHub 把它重定向到 .../releases/tag/<版本>（不含预发布版）。
// 用重定向而不是 GitHub API：不占 API 的限额（每个 IP 每小时 60 次）。
var latestURL = "https://github.com/" + Repo + "/releases/latest"

// Latest 返回最新发布的版本号。直接连不上 GitHub 时经加速代理再查（代理也转发重定向）：先用 proxy（记着的代理，可以为空），
// 再依次用 GitHubProxies 里的其他代理。都查不到时返回直接查询的错误。
//
// via 是查到版本的加速代理（主机名），直接从 GitHub 查到时为空。经代理查到的版本号由代理决定，可能是 GitHub 上没有的
// 版本：界面写明「查询自 <代理>」；下载时能连上 GitHub 就按 GitHub 上这个版本的 SHA256SUMS 核对，GitHub 上没有
// 这个版本时不安装（见 fetchFirst）。节点升级的版本是面板自己正在运行的版本，不是这里查到的，所以这个版本号不会直接下发给节点。
func Latest(ctx context.Context, proxy string) (version, via string, err error) {
	return viaProxies(ctx, proxy, latestURL, latest)
}

// feedURL 是发布列表的 Atom 订阅（最近的十几个版本，含预发布版），同样不占 GitHub API 的限额。
var feedURL = "https://github.com/" + Repo + "/releases.atom"

// LatestIn 返回渠道 channel 能用的最新版本：正式版渠道同 Latest；预发布渠道从发布列表里取版本号最大的一个
// （含正式版：v0.37.1 发布后，v0.37.1-pre.2 的面板在预发布渠道里也能更新到它）。查询和经代理的规则同 Latest。
func LatestIn(ctx context.Context, channel, proxy string) (version, via string, err error) {
	if channel != ChannelPre {
		return Latest(ctx, proxy)
	}
	return viaProxies(ctx, proxy, feedURL, newestInFeed)
}

// viaProxies 先直接查 url，连不上时先经 proxy（记着的代理，可以为空），再依次经 GitHubProxies 里的其他代理查。
// 都查不到时返回直接查询的错误。
func viaProxies(ctx context.Context, proxy, url string, get func(context.Context, string, time.Duration) (string, error)) (string, string, error) {
	v, err := get(ctx, url, 15*time.Second)
	if err == nil {
		return v, "", nil
	}
	tried := map[string]bool{}
	for _, p := range append([]string{proxy}, knownProxies...) {
		if p == "" || tried[p] || ctx.Err() != nil {
			continue
		}
		tried[p] = true
		if pv, perr := get(ctx, p+url, 10*time.Second); perr == nil {
			return pv, hostOf(p), nil
		}
	}
	return "", "", err
}

// feedTagRe 只认每一项的链接属性：正文是转义过的 HTML（引号写成 &quot;），更新说明里提到的版本链接不会被当成发布。
var feedTagRe = regexp.MustCompile(`href="https://github\.com/` + regexp.QuoteMeta(Repo) + `/releases/tag/([^"]+)"`)

// newestInFeed 取发布列表里版本号最大、已经发布的版本。发布列表也列出没有 Release 的标签（推送了标签、发布流程
// 失败的版本，例如 v0.38.0-pre.1）：从大到小逐个看 releases/download/<版本>/SHA256SUMS，没有（404）就跳过，
// 不然面板会提示一个下载不了的版本。经加速代理查时，SHA256SUMS 也经同一个代理查。
func newestInFeed(ctx context.Context, url string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	b, err := fetch(ctx, url, 4<<20, nil, nil)
	if err != nil {
		return "", i18n.Detail(i18n.New("无法连接 GitHub，请检查面板的网络后重试"), err)
	}
	var tags []string
	for _, m := range feedTagRe.FindAllStringSubmatch(string(b), -1) {
		if IsVersion(m[1]) && !slices.Contains(tags, m[1]) {
			tags = append(tags, m[1])
		}
	}
	if len(tags) == 0 {
		return "", i18n.New("GitHub 没有返回发布列表，请稍后重试")
	}
	slices.SortFunc(tags, func(a, b string) int { return compare(b, a) })
	download := strings.TrimSuffix(url, "releases.atom") + "releases/download/"
	for _, tag := range tags {
		_, err := fetch(ctx, download+tag+"/SHA256SUMS", 64<<10, nil, nil)
		var se statusError
		switch {
		case err == nil:
			return tag, nil
		case errors.As(err, &se) && se.code == http.StatusNotFound:
			continue
		default:
			return "", i18n.Detail(i18n.Errorf("无法确认 %s 是否已经发布，请稍后重试", tag), err)
		}
	}
	return "", i18n.New("发布列表里的版本都还没有发布文件，请稍后重试")
}

func latest(ctx context.Context, url string, timeout time.Duration) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	client := &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", i18n.Detail(i18n.New("无法连接 GitHub，请检查面板的网络后重试"), err)
	}
	defer resp.Body.Close()
	v := path.Base(resp.Header.Get("Location"))
	if resp.StatusCode/100 != 3 || !IsVersion(v) {
		return "", i18n.Errorf("GitHub 没有返回最新版本（HTTP %d），请稍后重试", resp.StatusCode)
	}
	return v, nil
}

// PageURL 返回某个版本的发布页面（有这个版本的更新说明）。
func PageURL(version string) string {
	return "https://github.com/" + Repo + "/releases/tag/" + version
}

// Older 判断版本 a 是否早于 b，按语义化版本号的先后（见 compare）。不是正式版本号（例如本地编译的 dev）时不比较，返回 false。
func Older(a, b string) bool {
	if !IsVersion(a) || !IsVersion(b) {
		return false
	}
	return compare(a, b) < 0
}

// compare 按语义化版本号比较两个版本号（都已经过 IsVersion），返回 -1、0、1：先比主、次、修订号；
// 相同时预发布版早于正式版（v0.37.1-pre.2 < v0.37.1），两个预发布版逐段比较预发布号，数字段按数值
// （pre.2 < pre.10），数字段早于字母段，前面都相同时段少的在前。「+」后面的构建信息不参与比较。
func compare(a, b string) int {
	coreA, preA := splitVersion(a)
	coreB, preB := splitVersion(b)
	for i := range coreA {
		if c := cmpInt(coreA[i], coreB[i]); c != 0 {
			return c
		}
	}
	switch {
	case preA == "" && preB == "":
		return 0
	case preA == "":
		return 1
	case preB == "":
		return -1
	}
	x, y := strings.Split(preA, "."), strings.Split(preB, ".")
	for i := 0; i < len(x) && i < len(y); i++ {
		p, errP := strconv.Atoi(x[i])
		q, errQ := strconv.Atoi(y[i])
		var c int
		switch {
		case errP == nil && errQ == nil:
			c = cmpInt(p, q)
		case errP == nil:
			c = -1
		case errQ == nil:
			c = 1
		default:
			c = strings.Compare(x[i], y[i])
		}
		if c != 0 {
			return c
		}
	}
	return cmpInt(len(x), len(y))
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// splitVersion 拆出主、次、修订号和预发布号（不含「-」，没有时为空），去掉构建信息。
func splitVersion(v string) ([3]int, string) {
	v, _, _ = strings.Cut(strings.TrimPrefix(v, "v"), "+")
	core, pre, _ := strings.Cut(v, "-")
	var out [3]int
	for i, p := range strings.SplitN(core, ".", 3) {
		out[i], _ = strconv.Atoi(p)
	}
	return out, pre
}
