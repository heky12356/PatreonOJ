package user

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"patreonoj/internal/config"
	"patreonoj/internal/models"
)

type avatarTransport func(*http.Request) (*http.Response, error)

func (f avatarTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// memAvatarStore 内存模拟对象存储，用于验证头像缓存的 OSS 读写与删除行为。
type memAvatarStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	gets    int
	puts    int
	dels    int
}

func newMemAvatarStore() *memAvatarStore {
	return &memAvatarStore{
		objects: make(map[string][]byte),
	}
}

func (m *memAvatarStore) objectStore(bucket, prefix string) *avatarObjectStore {
	return &avatarObjectStore{
		bucket: bucket,
		prefix: prefix,
		get: func(_ context.Context, b, key string) ([]byte, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.gets++
			data, ok := m.objects[b+"/"+key]
			if !ok {
				return nil, os.ErrNotExist
			}
			cp := make([]byte, len(data))
			copy(cp, data)
			return cp, nil
		},
		put: func(_ context.Context, b, key string, data []byte, _ string) error {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.puts++
			cp := make([]byte, len(data))
			copy(cp, data)
			m.objects[b+"/"+key] = cp
			return nil
		},
		del: func(_ context.Context, b, key string) error {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.dels++
			delete(m.objects, b+"/"+key)
			return nil
		},
	}
}

func (m *memAvatarStore) raw(bucket, key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objects[bucket+"/"+key]
	if !ok {
		return nil, false
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	return cp, true
}

func TestAvatarOrderAndConsent(t *testing.T) {
	db := newUserServiceTestDB(t)
	u := seedUserForService(t, db, "alice", "owner-uuid")
	svc := NewUserService(db)
	avatars := NewAvatarService(db, nil, "bucket")
	t.Cleanup(func() { _ = avatars.Shutdown(context.Background()) })
	upload := pixelAvatar("upload")
	remote := pixelAvatar("gravatar")
	gravatarCalls, reads := 0, 0
	avatars.read = func(_ context.Context, bucket, key string) ([]byte, error) {
		reads++
		if bucket != "bucket" || key != "avatars/owner-uuid/avatar.png" {
			t.Fatalf("unexpected key %s/%s", bucket, key)
		}
		return upload, nil
	}
	avatars.http.Transport = avatarTransport(func(req *http.Request) (*http.Response, error) {
		gravatarCalls++
		if req.URL.Scheme != "https" || req.URL.Host != "gravatar.com" || req.URL.Path != "/avatar/84059b07d4be67b806386c0aad8070a23f18836bbaae342275dc0a83414c32ee" || req.URL.Query().Get("d") != "404" || req.Header.Get("Cookie") != "" {
			t.Fatal("unexpected Gravatar request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(remote))}, nil
	})
	get := func() []byte {
		t.Helper()
		data, err := avatars.Image(context.Background(), u.UUID)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	update := func(input UserUpdateInput) {
		t.Helper()
		if _, err := svc.UpdateByUUID(u.UUID, input); err != nil {
			t.Fatal(err)
		}
	}
	local := get()
	if u.GravatarEnabled || !bytes.Equal(local, pixelAvatar(u.UUID)) || bytes.Equal(local, pixelAvatar("other-uuid")) {
		t.Fatal("invalid default avatar")
	}
	img, err := png.Decode(bytes.NewReader(local))
	if err != nil {
		t.Fatal(err)
	}
	r, g, b, _ := img.At(avatarSize/2, avatarSize/2).RGBA()
	if r>>8 != 136 || g>>8 != 157 || b>>8 != 92 {
		t.Fatal("pixel palette differs from frontend")
	}
	email := " MyEmailAddress@example.com "
	update(UserUpdateInput{Email: &email})
	if !bytes.Equal(local, get()) || gravatarCalls != 0 {
		t.Fatal("email changed pixels or caused lookup without consent")
	}
	yes, no := true, false
	file := "/oss/bucket/avatars/owner-uuid/avatar.png"
	update(UserUpdateInput{GravatarEnabled: &yes, AvatarURL: &file})
	if !bytes.Equal(get(), upload) || reads != 1 || gravatarCalls != 0 {
		t.Fatalf("uploaded avatar must take priority, reads=%d gravatar=%d", reads, gravatarCalls)
	}
	empty := ""
	update(UserUpdateInput{AvatarURL: &empty})
	if !bytes.Equal(get(), remote) || !bytes.Equal(get(), remote) || gravatarCalls != 1 {
		t.Fatal("expected one cached Gravatar lookup")
	}
	update(UserUpdateInput{GravatarEnabled: &no})
	if !bytes.Equal(get(), local) || gravatarCalls != 1 {
		t.Fatal("opt-out did not take effect immediately")
	}
	update(UserUpdateInput{Email: &empty, GravatarEnabled: &yes})
	if !bytes.Equal(get(), local) || gravatarCalls != 1 {
		t.Fatal("empty email should not leave the server")
	}
	if _, err := avatars.Image(context.Background(), "unknown"); !errors.Is(err, ErrUserNotFound) {
		t.Fatalf("unknown UUID: %v", err)
	}
}

func TestAvatarFallbacks(t *testing.T) {
	db := newUserServiceTestDB(t)
	u := seedUserForService(t, db, "alice", "owner-uuid")
	if err := db.Model(&u).Updates(map[string]any{"gravatar_enabled": true, "email": "alice@example.test", "avatar_url": "oss/bucket/avatars/owner-uuid/avatar.jpg"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		wantCalls int
	}{
		// 默认 fallback_to_md5=true 时，404 会先试 sha256 再试 md5 共 2 次请求，均 404 时算法保持 sha256
		{"missing", 404, "", 2},
		{"bad image", 200, "<html>", 1},
		{"unavailable", 503, "", 1},
		{"oversize", 200, strings.Repeat("x", 1<<20+1), 1},
		{"redirect", 302, "", 1},
		{"timeout", 0, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			avatars := NewAvatarService(db, nil, "bucket")
			t.Cleanup(func() { _ = avatars.Shutdown(context.Background()) })
			avatars.read = func(context.Context, string, string) ([]byte, error) { return nil, errors.New("missing upload") }
			avatars.http.Timeout = 100 * time.Millisecond
			calls := 0
			avatars.http.Transport = avatarTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if tc.status == 0 {
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body)), Header: http.Header{"Location": []string{"https://other.example.test/"}}}, nil
			})
			got, err := avatars.Image(context.Background(), u.UUID)
			if err != nil || !bytes.Equal(got, pixelAvatar(u.UUID)) || calls != tc.wantCalls {
				t.Fatalf("回退行为不符合预期: err=%v, requests=%d, want=%d", err, calls, tc.wantCalls)
			}
			if alg := avatars.currentHashAlgorithm(); alg != "sha256" {
				t.Fatalf("失败场景下算法不应被修改，期望 sha256，实际 %s", alg)
			}
		})
	}
}

func TestAvatarUploadScope(t *testing.T) {
	s := NewAvatarService(nil, nil, "bucket")
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	for _, url := range []string{"https://example.test/avatars/u/file.jpg", "/oss/bucket/avatars/u/../../cases/file", "avatars/other/file", "/oss/wrong/avatars/u/file", "avatars/u/%2e%2e/file", "/oss/bucket/cases/input.txt"} {
		if key := s.uploadKey(models.User{UUID: "u", AvatarURL: url}); key != "" {
			t.Errorf("unexpected object read: %q", key)
		}
	}
}

func makeAvatarHeader(etag, lastModified string) http.Header {
	h := make(http.Header)
	if etag != "" {
		h.Set("ETag", etag)
	}
	if lastModified != "" {
		h.Set("Last-Modified", lastModified)
	}
	return h
}

func TestAvatarOSSCachePersistenceAndRestart(t *testing.T) {
	db := newUserServiceTestDB(t)
	u := seedUserForService(t, db, "alice", "oss-cache-uuid")
	if err := db.Model(&u).Updates(map[string]any{
		"gravatar_enabled": true,
		"email":            "alice@example.test",
	}).Error; err != nil {
		t.Fatal(err)
	}

	store := newMemAvatarStore()
	remote := pixelAvatar("gravatar-oss-v1")

	// 实例 1：拉取 Gravatar 成功后写入模拟 OSS
	s1 := NewAvatarService(db, nil, "bucket")
	t.Cleanup(func() { _ = s1.Shutdown(context.Background()) })
	s1.cache = newAvatarCache(store.objectStore("bucket", s1.cfg.cachePrefix))
	s1Calls := 0
	s1.http.Transport = avatarTransport(func(req *http.Request) (*http.Response, error) {
		s1Calls++
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader(remote)),
			Header:     makeAvatarHeader(`"etag-oss-1"`, "Mon, 01 Jan 2026 00:00:00 GMT"),
		}, nil
	})

	got1, err := s1.Image(context.Background(), u.UUID)
	if err != nil {
		t.Fatalf("首次获取头像失败: %v", err)
	}
	if !bytes.Equal(got1, remote) || s1Calls != 1 {
		t.Fatalf("首次拉取结果异常: calls=%d", s1Calls)
	}

	imgBytes, ok := store.raw("bucket", "avatar_cache/"+u.UUID+".png")
	if !ok || !bytes.Equal(imgBytes, remote) {
		t.Fatalf("模拟 OSS 未正确写入 avatar_cache/%s.png", u.UUID)
	}
	metaBytes, ok := store.raw("bucket", "avatar_cache/"+u.UUID+".json")
	if !ok {
		t.Fatalf("模拟 OSS 未正确写入 avatar_cache/%s.json", u.UUID)
	}
	var meta avatarCacheMeta
	if err := json.Unmarshal(metaBytes, &meta); err != nil {
		t.Fatalf("解析 OSS 缓存元数据失败: %v", err)
	}
	if meta.UUID != u.UUID || meta.Source != avatarSourceGravatar || meta.ETag != `"etag-oss-1"` || !meta.HasImageFile {
		t.Fatalf("OSS 缓存元数据不符合预期: %+v", meta)
	}

	// 实例 2：模拟服务冷重启，内存缓存为空，直接从模拟 OSS 命中，不再触发 Gravatar 网络请求
	s2 := NewAvatarService(db, nil, "bucket")
	t.Cleanup(func() { _ = s2.Shutdown(context.Background()) })
	s2.cache = newAvatarCache(store.objectStore("bucket", s2.cfg.cachePrefix))
	s2Calls := 0
	s2.http.Transport = avatarTransport(func(req *http.Request) (*http.Response, error) {
		s2Calls++
		return nil, errors.New("冷启动命中 OSS 缓存时不应触发网络请求")
	})

	got2, err := s2.Image(context.Background(), u.UUID)
	if err != nil {
		t.Fatalf("冷启动从 OSS 读取头像失败: %v", err)
	}
	if !bytes.Equal(got2, remote) || s2Calls != 0 {
		t.Fatalf("冷启动未能命中模拟 OSS 缓存: calls=%d", s2Calls)
	}
}

func TestAvatarStaleWhileRevalidate304And200(t *testing.T) {
	db := newUserServiceTestDB(t)
	u := seedUserForService(t, db, "alice", "swr-uuid")
	if err := db.Model(&u).Updates(map[string]any{
		"gravatar_enabled": true,
		"email":            "alice@example.test",
	}).Error; err != nil {
		t.Fatal(err)
	}

	store := newMemAvatarStore()
	cfg := config.AvatarConfig{
		CachePrefix: "avatar_cache/",
		Gravatar: config.GravatarConfig{
			BaseURL:        "https://gravatar.com/avatar",
			HashAlgorithm:  "sha256",
			FallbackToMD5:  true,
			TimeoutSeconds: 5,
			Rating:         "g",
			FreshTTL:       60,
			StaleTTL:       600,
			ErrorTTL:       30,
		},
	}

	s := NewAvatarServiceWithConfig(db, nil, "bucket", cfg)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown 等待后台协程失败: %v", err)
		}
	})
	s.cache = newAvatarCache(store.objectStore("bucket", s.cfg.cachePrefix))

	var clockMu sync.Mutex
	currentTime := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return currentTime
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		currentTime = currentTime.Add(d)
		clockMu.Unlock()
	}

	imgV1 := pixelAvatar("gravatar-swr-v1")
	imgV2 := pixelAvatar("gravatar-swr-v2")
	const (
		etagV1   = `"etag-v1"`
		etagV2   = `"etag-v2"`
		lastMod1 = "Mon, 01 Jan 2026 00:00:00 GMT"
		lastMod2 = "Tue, 02 Jan 2026 00:00:00 GMT"
	)

	var reqMu sync.Mutex
	reqCount := 0
	var gotIfNoneMatch []string
	var gotIfModSince []string

	s.http.Transport = avatarTransport(func(req *http.Request) (*http.Response, error) {
		reqMu.Lock()
		reqCount++
		step := reqCount
		gotIfNoneMatch = append(gotIfNoneMatch, req.Header.Get("If-None-Match"))
		gotIfModSince = append(gotIfModSince, req.Header.Get("If-Modified-Since"))
		reqMu.Unlock()

		switch step {
		case 1:
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(imgV1)),
				Header:     makeAvatarHeader(etagV1, lastMod1),
			}, nil
		case 2:
			return &http.Response{
				StatusCode: http.StatusNotModified,
				Body:       io.NopCloser(bytes.NewReader(nil)),
				Header:     makeAvatarHeader(etagV1, lastMod1),
			}, nil
		case 3:
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(imgV2)),
				Header:     makeAvatarHeader(etagV2, lastMod2),
			}, nil
		default:
			return nil, errors.New("收到预期之外的 Gravatar 请求")
		}
	})

	// 1. 首次拉取写入新鲜缓存
	got, err := s.Image(context.Background(), u.UUID)
	if err != nil || !bytes.Equal(got, imgV1) {
		t.Fatalf("首次获取头像异常: err=%v", err)
	}

	// 2. 新鲜期内（+30s < 60s）直接命中缓存，不发请求
	advance(30 * time.Second)
	got, err = s.Image(context.Background(), u.UUID)
	if err != nil || !bytes.Equal(got, imgV1) {
		t.Fatalf("新鲜期命中缓存异常: err=%v", err)
	}
	reqMu.Lock()
	if reqCount != 1 {
		reqMu.Unlock()
		t.Fatalf("新鲜期内不应发起网络请求，实际请求数=%d", reqCount)
	}
	reqMu.Unlock()

	// 3. 推进到宽限期（+90s > 60s 且 < 600s）：立即返回旧图，后台发送条件请求并收到 304 延长新鲜期
	advance(60 * time.Second)
	got, err = s.Image(context.Background(), u.UUID)
	if err != nil || !bytes.Equal(got, imgV1) {
		t.Fatalf("宽限期应立即返回旧图: err=%v", err)
	}
	s.bgWG.Wait()

	reqMu.Lock()
	if reqCount != 2 {
		reqMu.Unlock()
		t.Fatalf("宽限期后台校验应发起第 2 次请求，实际请求数=%d", reqCount)
	}
	if gotIfNoneMatch[1] != etagV1 || gotIfModSince[1] != lastMod1 {
		reqMu.Unlock()
		t.Fatalf("304 校验未携带正确条件请求头: If-None-Match=%q If-Modified-Since=%q", gotIfNoneMatch[1], gotIfModSince[1])
	}
	reqMu.Unlock()

	// 收到 304 后新鲜期被延长至 +90s + 60s = +150s，此时推进 30s（到 +120s）应仍命中缓存且保留旧图
	advance(30 * time.Second)
	got, err = s.Image(context.Background(), u.UUID)
	if err != nil || !bytes.Equal(got, imgV1) {
		t.Fatalf("304 续期后新鲜期命中异常: err=%v", err)
	}
	reqMu.Lock()
	if reqCount != 2 {
		reqMu.Unlock()
		t.Fatalf("304 续期后的新鲜期内不应再次请求，实际请求数=%d", reqCount)
	}
	reqMu.Unlock()

	// 4. 再次进入宽限期（+180s > +150s）：立即返回旧图，后台条件请求收到 200 新图覆盖内存与模拟 OSS
	advance(60 * time.Second)
	got, err = s.Image(context.Background(), u.UUID)
	if err != nil || !bytes.Equal(got, imgV1) {
		t.Fatalf("第二次进入宽限期应先返回旧图: err=%v", err)
	}
	s.bgWG.Wait()

	reqMu.Lock()
	if reqCount != 3 {
		reqMu.Unlock()
		t.Fatalf("第二次宽限期应发起第 3 次请求，实际请求数=%d", reqCount)
	}
	if gotIfNoneMatch[2] != etagV1 || gotIfModSince[2] != lastMod1 {
		reqMu.Unlock()
		t.Fatalf("第 3 次条件请求头异常: If-None-Match=%q If-Modified-Since=%q", gotIfNoneMatch[2], gotIfModSince[2])
	}
	reqMu.Unlock()

	// 再次读取应直接命中更新后的内存缓存（imgV2），且模拟 OSS 中也被覆盖
	got, err = s.Image(context.Background(), u.UUID)
	if err != nil || !bytes.Equal(got, imgV2) {
		t.Fatalf("收到 200 新图后未覆盖内存缓存: err=%v", err)
	}
	ossImg, ok := store.raw("bucket", "avatar_cache/"+u.UUID+".png")
	if !ok || !bytes.Equal(ossImg, imgV2) {
		t.Fatal("收到 200 新图后未覆盖模拟 OSS 图片缓存")
	}
	ossMetaBytes, ok := store.raw("bucket", "avatar_cache/"+u.UUID+".json")
	if !ok {
		t.Fatal("模拟 OSS 缺少元数据文件")
	}
	var meta avatarCacheMeta
	if err := json.Unmarshal(ossMetaBytes, &meta); err != nil {
		t.Fatalf("解析更新后的 OSS 元数据失败: %v", err)
	}
	if meta.ETag != etagV2 || meta.LastModified != lastMod2 {
		t.Fatalf("OSS 元数据未更新为新图信息: %+v", meta)
	}
}

func TestAvatarToggleImmediatelyOverwrites(t *testing.T) {
	db := newUserServiceTestDB(t)
	u := seedUserForService(t, db, "alice", "toggle-uuid")
	svc := NewUserService(db)
	store := newMemAvatarStore()

	avatars := NewAvatarService(db, nil, "bucket")
	t.Cleanup(func() { _ = avatars.Shutdown(context.Background()) })
	avatars.cache = newAvatarCache(store.objectStore("bucket", avatars.cfg.cachePrefix))

	imgV1 := pixelAvatar("toggle-v1")
	imgV2 := pixelAvatar("toggle-v2")
	calls := 0
	var seenIfNoneMatch []string
	var seenIfModSince []string

	avatars.http.Transport = avatarTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		seenIfNoneMatch = append(seenIfNoneMatch, req.Header.Get("If-None-Match"))
		seenIfModSince = append(seenIfModSince, req.Header.Get("If-Modified-Since"))
		if calls == 1 {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(imgV1)),
				Header:     makeAvatarHeader(`"toggle-etag-1"`, "Mon, 01 Jan 2026 00:00:00 GMT"),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader(imgV2)),
			Header:     makeAvatarHeader(`"toggle-etag-2"`, "Tue, 02 Jan 2026 00:00:00 GMT"),
		}, nil
	})

	yes, no := true, false
	email := "alice@example.test"
	if _, err := svc.UpdateByUUID(u.UUID, UserUpdateInput{Email: &email, GravatarEnabled: &yes}); err != nil {
		t.Fatal(err)
	}

	// 1. 开启 Gravatar 后拉取并写入模拟 OSS
	got, err := avatars.Image(context.Background(), u.UUID)
	if err != nil || !bytes.Equal(got, imgV1) || calls != 1 {
		t.Fatalf("开启 Gravatar 首次拉取异常: err=%v calls=%d", err, calls)
	}
	if _, ok := store.raw("bucket", "avatar_cache/"+u.UUID+".png"); !ok {
		t.Fatal("期望模拟 OSS 已写入头像图片")
	}

	// 2. 关闭 Gravatar 并调用 Invalidate：立即删除模拟 OSS 缓存并切回像素头像
	if _, err := svc.UpdateByUUID(u.UUID, UserUpdateInput{GravatarEnabled: &no}); err != nil {
		t.Fatal(err)
	}
	avatars.Invalidate(u.UUID)
	if _, ok := store.raw("bucket", "avatar_cache/"+u.UUID+".png"); ok {
		t.Fatal("关闭 Gravatar/Invalidate 后应立即删除模拟 OSS 图片缓存")
	}
	if _, ok := store.raw("bucket", "avatar_cache/"+u.UUID+".json"); ok {
		t.Fatal("关闭 Gravatar/Invalidate 后应立即删除模拟 OSS 元数据缓存")
	}
	got, err = avatars.Image(context.Background(), u.UUID)
	if err != nil || !bytes.Equal(got, pixelAvatar(u.UUID)) || calls != 1 {
		t.Fatalf("关闭 Gravatar 后应立即切回像素头像且不请求上游: err=%v calls=%d", err, calls)
	}

	// 3. 重新开启 Gravatar 并调用 Invalidate：跳过旧缓存与条件请求，立即执行全新覆盖拉取
	if _, err := svc.UpdateByUUID(u.UUID, UserUpdateInput{GravatarEnabled: &yes}); err != nil {
		t.Fatal(err)
	}
	avatars.Invalidate(u.UUID)
	got, err = avatars.Image(context.Background(), u.UUID)
	if err != nil || !bytes.Equal(got, imgV2) || calls != 2 {
		t.Fatalf("重新开启 Gravatar 后应立即拉取新图: err=%v calls=%d", err, calls)
	}
	if seenIfNoneMatch[1] != "" || seenIfModSince[1] != "" {
		t.Fatalf("重新开启后的全新拉取不应携带条件请求头: If-None-Match=%q If-Modified-Since=%q", seenIfNoneMatch[1], seenIfModSince[1])
	}
	ossImg, ok := store.raw("bucket", "avatar_cache/"+u.UUID+".png")
	if !ok || !bytes.Equal(ossImg, imgV2) {
		t.Fatal("重新开启后模拟 OSS 缓存未覆盖为新图")
	}
}

func TestAvatarSHA256FallbackToMD5AndAutoUpdateConfig(t *testing.T) {
	db := newUserServiceTestDB(t)
	alice := seedUserForService(t, db, "alice", "fallback-alice")
	bob := seedUserForService(t, db, "bob", "fallback-bob")
	if err := db.Model(&alice).Updates(map[string]any{
		"gravatar_enabled": true,
		"email":            "alice@example.test",
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&bob).Updates(map[string]any{
		"gravatar_enabled": true,
		"email":            "bob@example.test",
	}).Error; err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	initialYAML := `# 头像配置测试注释
database:
  type: sqlite
avatar:
  # 镜像源配置
  gravatar:
    base_url: https://cravatar.cn/avatar
    hash_algorithm: sha256 # 自动降级后应更新为 md5
    fallback_to_md5: true
`
	if err := os.WriteFile(cfgPath, []byte(initialYAML), 0600); err != nil {
		t.Fatal(err)
	}

	avatars := NewAvatarServiceWithConfig(db, nil, "bucket", config.AvatarConfig{
		CachePrefix: "avatar_cache/",
		Gravatar: config.GravatarConfig{
			BaseURL:        "https://cravatar.cn/avatar",
			HashAlgorithm:  "sha256",
			FallbackToMD5:  true,
			TimeoutSeconds: 5,
			Rating:         "g",
			FreshTTL:       3600,
			StaleTTL:       86400,
			ErrorTTL:       60,
		},
	})
	t.Cleanup(func() { _ = avatars.Shutdown(context.Background()) })
	avatars.persistHashAlgorithm = func(alg string) error {
		return config.UpdateGravatarHashAlgorithmInFile(cfgPath, alg)
	}

	aliceSHA := hashGravatarEmail("alice@example.test", "sha256")
	aliceMD5 := hashGravatarEmail("alice@example.test", "md5")
	bobMD5 := hashGravatarEmail("bob@example.test", "md5")
	imgAlice := pixelAvatar("alice-md5-avatar")
	imgBob := pixelAvatar("bob-md5-avatar")

	var paths []string
	avatars.http.Transport = avatarTransport(func(req *http.Request) (*http.Response, error) {
		paths = append(paths, req.URL.Path)
		switch req.URL.Path {
		case "/avatar/" + aliceSHA:
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
		case "/avatar/" + aliceMD5:
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(imgAlice))}, nil
		case "/avatar/" + bobMD5:
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(imgBob))}, nil
		default:
			t.Errorf("收到非预期的 Gravatar 请求路径: %s", req.URL.Path)
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
	})

	// 1. Alice 首次请求：sha256 返回 404，自动回退 md5 返回 200，并记忆切换为 md5 且更新配置文件
	gotAlice, err := avatars.Image(context.Background(), alice.UUID)
	if err != nil || !bytes.Equal(gotAlice, imgAlice) {
		t.Fatalf("Alice 回退 md5 获取头像失败: err=%v", err)
	}
	if len(paths) != 2 || paths[0] != "/avatar/"+aliceSHA || paths[1] != "/avatar/"+aliceMD5 {
		t.Fatalf("Alice 请求顺序不符合预期: %v", paths)
	}
	if alg := avatars.currentHashAlgorithm(); alg != "md5" {
		t.Fatalf("回退成功后内存算法应切换为 md5，实际为 %s", alg)
	}

	updatedBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	updatedYAML := string(updatedBytes)
	for _, want := range []string{
		"# 头像配置测试注释",
		"# 镜像源配置",
		"# 自动降级后应更新为 md5",
		"hash_algorithm: md5",
	} {
		if !strings.Contains(updatedYAML, want) {
			t.Fatalf("自动回写后的 config.yaml 缺少预期内容 %q:\n%s", want, updatedYAML)
		}
	}

	// 2. Bob（不同邮箱）后续请求：直接发 md5，仅 1 次请求
	gotBob, err := avatars.Image(context.Background(), bob.UUID)
	if err != nil || !bytes.Equal(gotBob, imgBob) {
		t.Fatalf("Bob 直接使用 md5 获取头像失败: err=%v", err)
	}
	if len(paths) != 3 || paths[2] != "/avatar/"+bobMD5 {
		t.Fatalf("Bob 应直接发起 1 次 md5 请求，实际请求路径列表: %v", paths)
	}
}
