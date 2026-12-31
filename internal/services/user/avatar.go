package user

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"log"
	"net/http"
	"net/mail"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"patreonoj/internal/config"
	"patreonoj/internal/models"
	"patreonoj/internal/oss"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	"gorm.io/gorm"
)

const avatarSize = 198

type avatarRuntimeConfig struct {
	cachePrefix   string
	baseURL       string
	baseHost      string
	proxyURL      string
	rating        string
	fallbackToMD5 bool
	timeout       time.Duration
	freshTTL      time.Duration
	staleTTL      time.Duration
	errorTTL      time.Duration
}

type avatarFlight struct {
	done chan struct{}
	body []byte
	err  error
}

type gravatarFetchResult struct {
	status       int
	body         []byte
	etag         string
	lastModified string
	algorithm    string
	notFound     bool
	retryWithMD5 bool
}

type AvatarService struct {
	db       *gorm.DB
	bucket   string
	read     func(context.Context, string, string) ([]byte, error)
	http     *http.Client
	cache    *avatarCache
	decoders chan struct{}

	cfg avatarRuntimeConfig
	now func() time.Time

	algMu                sync.RWMutex
	hashAlg              string
	persistHashAlgorithm func(string) error

	flightMu      sync.Mutex
	pending       map[string]*avatarFlight
	revalidating  map[string]struct{}
	invalidations map[string]uint64

	bgSem    chan struct{}
	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup
}

func NewAvatarService(db *gorm.DB, store *oss.OSS, bucket string) *AvatarService {
	return NewAvatarServiceWithConfig(db, store, bucket, config.AvatarConfig{})
}

func NewAvatarServiceWithConfig(db *gorm.DB, store *oss.OSS, bucket string, cfg config.AvatarConfig) *AvatarService {
	rt, initAlg := resolveAvatarRuntimeConfig(cfg)
	bgCtx, bgCancel := context.WithCancel(context.Background())

	var objStore *avatarObjectStore
	if store != nil && strings.TrimSpace(bucket) != "" {
		objStore = &avatarObjectStore{
			bucket: bucket,
			prefix: rt.cachePrefix,
			get:    store.GetObjectBytes,
			put: func(ctx context.Context, b, key string, data []byte, contentType string) error {
				_, err := store.UploadFile(ctx, b, key, bytesReader(data), int64(len(data)), contentType)
				return err
			},
			del: store.DeleteFile,
		}
	}

	s := &AvatarService{
		db:                   db,
		bucket:               bucket,
		cache:                newAvatarCache(objStore),
		decoders:             make(chan struct{}, 2),
		cfg:                  rt,
		now:                  time.Now,
		hashAlg:              initAlg,
		persistHashAlgorithm: config.UpdateGravatarHashAlgorithm,
		pending:              make(map[string]*avatarFlight),
		revalidating:         make(map[string]struct{}),
		invalidations:        make(map[string]uint64),
		bgSem:                make(chan struct{}, 4),
		bgCtx:                bgCtx,
		bgCancel:             bgCancel,
	}
	s.http = buildAvatarHTTPClient(rt, s.isAllowedRedirectHost)
	if store != nil {
		s.read = store.GetObjectBytes
	}
	return s
}

func resolveAvatarRuntimeConfig(cfg config.AvatarConfig) (avatarRuntimeConfig, string) {
	prefix := strings.TrimPrefix(strings.TrimSpace(cfg.CachePrefix), "/")
	if prefix == "" {
		prefix = "avatar_cache/"
	}
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}

	baseURL := strings.TrimRight(strings.TrimSpace(cfg.Gravatar.BaseURL), "/")
	if baseURL == "" {
		baseURL = "https://gravatar.com/avatar"
	}
	baseHost := "gravatar.com"
	if parsed, err := url.Parse(baseURL); err == nil && parsed.Host != "" {
		baseHost = strings.ToLower(parsed.Host)
	}

	rating := strings.ToLower(strings.TrimSpace(cfg.Gravatar.Rating))
	switch rating {
	case "g", "pg", "r", "x":
	default:
		rating = "g"
	}

	alg := strings.ToLower(strings.TrimSpace(cfg.Gravatar.HashAlgorithm))
	if alg != "md5" {
		alg = "sha256"
	}

	// 若调用方传入的是零值配置（如旧的单测或未显式设置），默认开启回退，仅当显式配置且关闭时为 false。
	fallbackToMD5 := cfg.Gravatar.FallbackToMD5
	if cfg.Gravatar.BaseURL == "" && cfg.Gravatar.HashAlgorithm == "" && cfg.Gravatar.TimeoutSeconds == 0 && !cfg.Gravatar.FallbackToMD5 {
		fallbackToMD5 = true
	}

	timeoutSec := cfg.Gravatar.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = 5
	}
	freshSec := cfg.Gravatar.FreshTTL
	if freshSec <= 0 {
		freshSec = 3600
	}
	staleSec := cfg.Gravatar.StaleTTL
	if staleSec < freshSec {
		staleSec = max(freshSec, 86400)
	}
	errorSec := cfg.Gravatar.ErrorTTL
	if errorSec <= 0 {
		errorSec = 60
	}

	return avatarRuntimeConfig{
		cachePrefix:   prefix,
		baseURL:       baseURL,
		baseHost:      baseHost,
		proxyURL:      strings.TrimSpace(cfg.Gravatar.ProxyURL),
		rating:        rating,
		fallbackToMD5: fallbackToMD5,
		timeout:       time.Duration(timeoutSec) * time.Second,
		freshTTL:      time.Duration(freshSec) * time.Second,
		staleTTL:      time.Duration(staleSec) * time.Second,
		errorTTL:      time.Duration(errorSec) * time.Second,
	}, alg
}

func buildAvatarHTTPClient(rt avatarRuntimeConfig, allowHost func(string) bool) *http.Client {
	var transport http.RoundTripper
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := base.Clone()
		if rt.proxyURL != "" {
			if parsedProxy, err := url.Parse(rt.proxyURL); err == nil && parsedProxy.Host != "" {
				cloned.Proxy = http.ProxyURL(parsedProxy)
			} else {
				log.Printf("[avatar] Gravatar 代理地址无效，将回退环境变量代理: %q", rt.proxyURL)
			}
		}
		transport = cloned
	}
	return &http.Client{
		Timeout:   rt.timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 2 || req.URL.Scheme != "https" || !allowHost(req.URL.Host) {
				return http.ErrUseLastResponse
			}
			req.Header.Del("Cookie")
			req.Header.Del("Authorization")
			return nil
		},
	}
}

func (s *AvatarService) isAllowedRedirectHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	if h == s.cfg.baseHost {
		return true
	}
	if isOfficialGravatarHost(s.cfg.baseHost) && isOfficialGravatarHost(h) {
		return true
	}
	if s.cfg.baseHost == "cravatar.cn" && h == "cravatar.com" {
		return true
	}
	return false
}

func isOfficialGravatarHost(host string) bool {
	return host == "gravatar.com" || host == "www.gravatar.com" || host == "secure.gravatar.com"
}

func (s *AvatarService) currentHashAlgorithm() string {
	s.algMu.RLock()
	defer s.algMu.RUnlock()
	return s.hashAlg
}

func (s *AvatarService) setHashAlgorithm(alg string) {
	s.algMu.Lock()
	s.hashAlg = alg
	s.algMu.Unlock()
}

// Shutdown 优雅等待后台头像校验任务结束。
func (s *AvatarService) Shutdown(ctx context.Context) error {
	s.bgCancel()
	done := make(chan struct{})
	go func() {
		s.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Invalidate 立即失效指定用户的内存与 OSS 头像缓存（例如用户切换 Gravatar 开关或修改邮箱后调用）。
func (s *AvatarService) Invalidate(uuid string) {
	if uuid == "" {
		return
	}
	s.flightMu.Lock()
	s.invalidations[uuid]++
	s.flightMu.Unlock()
	s.cache.Delete(context.Background(), uuid)
}

func (s *AvatarService) invalidationGen(uuid string) uint64 {
	s.flightMu.Lock()
	defer s.flightMu.Unlock()
	return s.invalidations[uuid]
}

// Image 按 UUID 获取头像 PNG：优先读取未过期缓存，宽限期内先返回旧图并后台做条件校验，配置变更时立即覆盖拉取。
func (s *AvatarService) Image(ctx context.Context, uuid string) ([]byte, error) {
	var u models.User
	err := s.db.WithContext(ctx).Select("uuid", "avatar_url", "gravatar_enabled", "email", "updated_at").Where("uuid = ?", uuid).First(&u).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrUserNotFound
	}
	if err != nil {
		return nil, err
	}

	profileSig := s.profileSignature(u)
	now := s.now()

	if entry, ok := s.cache.Get(ctx, u.UUID); ok && entry.meta.ProfileSig == profileSig {
		if now.Before(entry.meta.FreshUntil) {
			if len(entry.body) > 0 {
				return entry.body, nil
			}
			if entry.meta.Source == avatarSourcePixel {
				return pixelAvatar(u.UUID), nil
			}
		}
		if entry.meta.Source == avatarSourceGravatar && len(entry.body) > 0 && now.Before(entry.meta.StaleUntil) {
			s.triggerRevalidate(u, profileSig, entry.meta)
			return entry.body, nil
		}
	}

	return s.doSingleflight(ctx, u.UUID, func() ([]byte, error) {
		// 进入 singleflight 后再检查一次，避免并发重复拉取。
		now := s.now()
		if entry, ok := s.cache.Get(ctx, u.UUID); ok && entry.meta.ProfileSig == profileSig && now.Before(entry.meta.FreshUntil) {
			if len(entry.body) > 0 {
				return entry.body, nil
			}
			if entry.meta.Source == avatarSourcePixel {
				return pixelAvatar(u.UUID), nil
			}
		}

		gen := s.invalidationGen(u.UUID)
		return s.loadFreshAvatar(ctx, u, profileSig, gen)
	})
}

func (s *AvatarService) profileSignature(u models.User) string {
	raw := fmt.Sprintf("%s\x00%d\x00%t\x00%s\x00%s\x00%s", u.UUID, u.UpdatedAt.UnixNano(), u.GravatarEnabled, u.AvatarURL, u.Email, s.cfg.baseURL)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func (s *AvatarService) doSingleflight(ctx context.Context, uuid string, fn func() ([]byte, error)) ([]byte, error) {
	s.flightMu.Lock()
	if current, ok := s.pending[uuid]; ok {
		s.flightMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-current.done:
			return current.body, current.err
		}
	}
	current := &avatarFlight{done: make(chan struct{})}
	s.pending[uuid] = current
	s.flightMu.Unlock()

	body, err := fn()

	s.flightMu.Lock()
	current.body, current.err = body, err
	delete(s.pending, uuid)
	close(current.done)
	s.flightMu.Unlock()
	return body, err
}

func (s *AvatarService) loadFreshAvatar(ctx context.Context, u models.User, profileSig string, gen uint64) ([]byte, error) {
	now := s.now()

	// 1. 优先使用用户已上传到 OSS 的头像
	if object := s.uploadKey(u); object != "" && s.read != nil {
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		body, err := s.read(readCtx, s.bucket, object)
		cancel()
		if err == nil {
			if avatar := s.thumbnail(ctx, body); avatar != nil {
				if s.invalidationGen(u.UUID) == gen {
					s.cache.Put(ctx, &avatarCacheEntry{
						meta: avatarCacheMeta{
							UUID:         u.UUID,
							ProfileSig:   profileSig,
							Source:       avatarSourceUpload,
							FetchedAt:    now,
							FreshUntil:   now.Add(s.cfg.freshTTL),
							StaleUntil:   now.Add(s.cfg.staleTTL),
							HasImageFile: true,
						},
						body: avatar,
					}, true)
				}
				return avatar, nil
			}
			log.Printf("[avatar] 上传头像解码失败，将尝试后续回退 uuid=%s key=%s", u.UUID, object)
		} else {
			log.Printf("[avatar] 读取上传头像失败，将尝试后续回退 uuid=%s key=%s err=%v", u.UUID, object, err)
		}
	}

	// 2. 开启 Gravatar 时拉取并覆盖缓存
	if u.GravatarEnabled && ctx.Err() == nil {
		res := s.fetchGravatar(ctx, u.UUID, u.Email, "", "", false)
		if res.status == http.StatusOK && len(res.body) > 0 {
			if s.invalidationGen(u.UUID) == gen {
				s.cache.Put(ctx, &avatarCacheEntry{
					meta: avatarCacheMeta{
						UUID:          u.UUID,
						ProfileSig:    profileSig,
						Source:        avatarSourceGravatar,
						ETag:          res.etag,
						LastModified:  res.lastModified,
						HashAlgorithm: res.algorithm,
						FetchedAt:     now,
						FreshUntil:    now.Add(s.cfg.freshTTL),
						StaleUntil:    now.Add(s.cfg.staleTTL),
						HasImageFile:  true,
					},
					body: res.body,
				}, true)
			}
			return res.body, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// 拉取失败：清理可能残留的旧 OSS 缓存，仅在内存做短时负缓存以防频繁打爆上游
		pixel := pixelAvatar(u.UUID)
		if s.invalidationGen(u.UUID) == gen {
			s.cache.Delete(ctx, u.UUID)
			s.cache.Put(ctx, &avatarCacheEntry{
				meta: avatarCacheMeta{
					UUID:         u.UUID,
					ProfileSig:   profileSig,
					Source:       avatarSourcePixel,
					FetchedAt:    now,
					FreshUntil:   now.Add(s.cfg.errorTTL),
					StaleUntil:   now.Add(s.cfg.errorTTL),
					HasImageFile: false,
				},
				body: pixel,
			}, false)
		}
		return pixel, nil
	}

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// 3. 未开启 Gravatar 且无上传头像：确保清除旧的 OSS 缓存文件，返回像素头像
	pixel := pixelAvatar(u.UUID)
	if s.invalidationGen(u.UUID) == gen {
		s.cache.Delete(ctx, u.UUID)
		s.cache.Put(ctx, &avatarCacheEntry{
			meta: avatarCacheMeta{
				UUID:         u.UUID,
				ProfileSig:   profileSig,
				Source:       avatarSourcePixel,
				FetchedAt:    now,
				FreshUntil:   now.Add(s.cfg.freshTTL),
				StaleUntil:   now.Add(s.cfg.freshTTL),
				HasImageFile: false,
			},
			body: pixel,
		}, false)
	}
	return pixel, nil
}

func (s *AvatarService) triggerRevalidate(u models.User, profileSig string, meta avatarCacheMeta) {
	s.flightMu.Lock()
	if _, busy := s.revalidating[u.UUID]; busy {
		s.flightMu.Unlock()
		return
	}
	gen := s.invalidations[u.UUID]
	s.revalidating[u.UUID] = struct{}{}
	s.flightMu.Unlock()

	select {
	case s.bgSem <- struct{}{}:
	default:
		s.flightMu.Lock()
		delete(s.revalidating, u.UUID)
		s.flightMu.Unlock()
		return
	}

	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		defer func() {
			<-s.bgSem
			s.flightMu.Lock()
			delete(s.revalidating, u.UUID)
			s.flightMu.Unlock()
		}()

		ctx, cancel := context.WithTimeout(s.bgCtx, s.cfg.timeout*2+avatarOSSOpTimeout)
		defer cancel()

		res := s.fetchGravatar(ctx, u.UUID, u.Email, meta.ETag, meta.LastModified, true)
		if s.invalidationGen(u.UUID) != gen {
			return
		}
		now := s.now()
		switch {
		case res.status == http.StatusNotModified:
			s.cache.UpdateMeta(ctx, u.UUID, profileSig, func(m *avatarCacheMeta) {
				m.FetchedAt = now
				m.FreshUntil = now.Add(s.cfg.freshTTL)
				m.StaleUntil = now.Add(s.cfg.staleTTL)
				if res.etag != "" {
					m.ETag = res.etag
				}
				if res.lastModified != "" {
					m.LastModified = res.lastModified
				}
			})
		case res.status == http.StatusOK && len(res.body) > 0:
			s.cache.Put(ctx, &avatarCacheEntry{
				meta: avatarCacheMeta{
					UUID:          u.UUID,
					ProfileSig:    profileSig,
					Source:        avatarSourceGravatar,
					ETag:          res.etag,
					LastModified:  res.lastModified,
					HashAlgorithm: res.algorithm,
					FetchedAt:     now,
					FreshUntil:    now.Add(s.cfg.freshTTL),
					StaleUntil:    now.Add(s.cfg.staleTTL),
					HasImageFile:  true,
				},
				body: res.body,
			}, true)
		case res.notFound:
			s.cache.Delete(ctx, u.UUID)
			s.cache.Put(ctx, &avatarCacheEntry{
				meta: avatarCacheMeta{
					UUID:         u.UUID,
					ProfileSig:   profileSig,
					Source:       avatarSourcePixel,
					FetchedAt:    now,
					FreshUntil:   now.Add(s.cfg.errorTTL),
					StaleUntil:   now.Add(s.cfg.errorTTL),
					HasImageFile: false,
				},
				body: pixelAvatar(u.UUID),
			}, false)
		default:
			// 临时网络失败或 5xx：保留旧头像继续提供服务，并退避 errorTTL 后再校验
			s.cache.UpdateMeta(ctx, u.UUID, profileSig, func(m *avatarCacheMeta) {
				nextFresh := now.Add(s.cfg.errorTTL)
				if nextFresh.After(m.StaleUntil) {
					nextFresh = m.StaleUntil
				}
				m.FreshUntil = nextFresh
			})
		}
	}()
}

// Only access this user's avatar objects. Never fetch a user-supplied URL.
func (s *AvatarService) uploadKey(u models.User) string {
	key := strings.TrimPrefix(strings.TrimSpace(u.AvatarURL), "/")
	key = strings.TrimPrefix(key, "oss/"+s.bucket+"/")
	if u.UUID == "" || strings.ContainsAny(u.UUID, "/\\") || !strings.HasPrefix(key, "avatars/"+u.UUID+"/") || path.Clean(key) != key || strings.ContainsAny(key, "\\%?#\x00") {
		return ""
	}
	return key
}

func (s *AvatarService) fetchGravatar(ctx context.Context, uuid, email, etag, lastModified string, allowConditional bool) gravatarFetchResult {
	email = strings.ToLower(strings.TrimSpace(email))
	if parsed, err := mail.ParseAddress(email); err != nil || parsed.Address != email {
		return gravatarFetchResult{notFound: true}
	}

	alg := s.currentHashAlgorithm()
	res := s.fetchGravatarOnce(ctx, uuid, email, alg, etag, lastModified, allowConditional)
	if res.status == http.StatusOK || res.status == http.StatusNotModified {
		return res
	}

	// 若当前使用 sha256 遇到 400/404/422 且允许回退，自动使用 md5 重试；成功后记忆并自动更新配置文件。
	if alg == "sha256" && s.cfg.fallbackToMD5 && res.retryWithMD5 && ctx.Err() == nil {
		md5Res := s.fetchGravatarOnce(ctx, uuid, email, "md5", "", "", false)
		if md5Res.status == http.StatusOK && len(md5Res.body) > 0 {
			s.setHashAlgorithm("md5")
			if s.persistHashAlgorithm != nil {
				if err := s.persistHashAlgorithm("md5"); err != nil {
					log.Printf("[avatar] sha256 失败且 md5 成功，已切换内存算法为 md5，但回写配置文件失败: %v", err)
				} else {
					log.Printf("[avatar] sha256 拉取失败但 md5 成功，已自动切换并更新配置 hash_algorithm=md5 host=%s", s.cfg.baseHost)
				}
			}
			return md5Res
		}
		if md5Res.notFound {
			res.notFound = true
		}
	}
	return res
}

func (s *AvatarService) fetchGravatarOnce(ctx context.Context, uuid, email, alg, etag, lastModified string, allowConditional bool) gravatarFetchResult {
	hashHex := hashGravatarEmail(email, alg)
	hashPrefix := hashHex
	if len(hashPrefix) > 8 {
		hashPrefix = hashPrefix[:8]
	}
	reqURL := fmt.Sprintf("%s/%s?s=%d&d=404&r=%s", s.cfg.baseURL, hashHex, avatarSize, s.cfg.rating)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		log.Printf("[avatar] 构造 Gravatar 请求失败 uuid=%s alg=%s err=%v", uuid, alg, err)
		return gravatarFetchResult{algorithm: alg}
	}
	if allowConditional {
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		if lastModified != "" {
			req.Header.Set("If-Modified-Since", lastModified)
		}
	}

	started := time.Now()
	resp, err := s.http.Do(req)
	cost := time.Since(started).Round(time.Millisecond)
	if err != nil {
		log.Printf("[avatar] Gravatar 请求失败 uuid=%s alg=%s hash=%s host=%s cost=%s err=%v", uuid, alg, hashPrefix, s.cfg.baseHost, cost, err)
		return gravatarFetchResult{algorithm: alg}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		return gravatarFetchResult{
			status:       http.StatusNotModified,
			etag:         strings.TrimSpace(resp.Header.Get("ETag")),
			lastModified: strings.TrimSpace(resp.Header.Get("Last-Modified")),
			algorithm:    alg,
		}
	}
	if resp.StatusCode != http.StatusOK {
		retryMD5 := resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity
		log.Printf("[avatar] Gravatar 响应非 200 uuid=%s alg=%s hash=%s host=%s status=%d cost=%s", uuid, alg, hashPrefix, s.cfg.baseHost, resp.StatusCode, cost)
		return gravatarFetchResult{
			status:       resp.StatusCode,
			algorithm:    alg,
			notFound:     resp.StatusCode == http.StatusNotFound,
			retryWithMD5: retryMD5,
		}
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, avatarMaxFileBytes+1))
	if err != nil || len(data) > avatarMaxFileBytes {
		log.Printf("[avatar] Gravatar 响应体读取失败或超限 uuid=%s alg=%s hash=%s host=%s size=%d cost=%s err=%v", uuid, alg, hashPrefix, s.cfg.baseHost, len(data), cost, err)
		return gravatarFetchResult{algorithm: alg}
	}
	thumb := s.thumbnail(ctx, data)
	if thumb == nil {
		log.Printf("[avatar] Gravatar 图片解码失败 uuid=%s alg=%s hash=%s host=%s bytes=%d cost=%s", uuid, alg, hashPrefix, s.cfg.baseHost, len(data), cost)
		return gravatarFetchResult{algorithm: alg}
	}
	return gravatarFetchResult{
		status:       http.StatusOK,
		body:         thumb,
		etag:         strings.TrimSpace(resp.Header.Get("ETag")),
		lastModified: strings.TrimSpace(resp.Header.Get("Last-Modified")),
		algorithm:    alg,
	}
}

func hashGravatarEmail(email, alg string) string {
	if alg == "md5" {
		sum := md5.Sum([]byte(email))
		return hex.EncodeToString(sum[:])
	}
	sum := sha256.Sum256([]byte(email))
	return hex.EncodeToString(sum[:])
}

// Re-encode a bounded square thumbnail so neither uploaded metadata nor upstream
// headers, redirects or non-image content reach the browser.
func (s *AvatarService) thumbnail(ctx context.Context, data []byte) []byte {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || int64(cfg.Width)*int64(cfg.Height) > 16_000_000 {
		return nil
	}
	select {
	case s.decoders <- struct{}{}:
		defer func() { <-s.decoders }()
	case <-ctx.Done():
		return nil
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	bounds := src.Bounds()
	side := min(bounds.Dx(), bounds.Dy())
	start := bounds.Min.Add(image.Pt((bounds.Dx()-side)/2, (bounds.Dy()-side)/2))
	dst := image.NewRGBA(image.Rect(0, 0, avatarSize, avatarSize))
	xdraw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, image.Rectangle{Min: start, Max: start.Add(image.Pt(side, side))}, draw.Src, nil)
	return encodeAvatar(dst)
}

func encodeAvatar(img image.Image) []byte {
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil
	}
	return buf.Bytes()
}

// Mirror four columns into a seven-cell pattern with a one-cell margin.
func pixelAvatar(uuid string) []byte {
	hash := fnv.New32a()
	hash.Write([]byte(uuid))
	seed := hash.Sum32()
	ink := color.RGBA{48 + uint8(seed&95), 68 + uint8(seed>>8&95), 80 + uint8(seed>>16&95), 255}
	bg := color.RGBA{234, 240, 245, 255}
	img := image.NewRGBA(image.Rect(0, 0, avatarSize, avatarSize))
	draw.Draw(img, img.Bounds(), image.NewUniform(bg), image.Point{}, draw.Src)
	const cell = avatarSize / 9
	for y := 0; y < 7; y++ {
		for x := 0; x < 7; x++ {
			if seed&(1<<(y*4+min(x, 6-x))) == 0 && !(x == 3 && y == 3) {
				continue
			}
			rect := image.Rect((x+1)*cell, (y+1)*cell, (x+2)*cell, (y+2)*cell)
			draw.Draw(img, rect, image.NewUniform(ink), image.Point{}, draw.Src)
		}
	}
	return encodeAvatar(img)
}
