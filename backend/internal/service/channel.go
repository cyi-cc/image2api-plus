package service

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"backend/internal/model"
	"backend/internal/repo"
	"backend/internal/upstream"

	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// ChannelService manages upstream vivid-protocol channels: CRUD, upstream key
// encryption at rest, model fetching/import/binding, and live balance probes.
// The actual request dispatch lives on V1Service (it owns concurrency + events).
type ChannelService struct {
	channels *repo.ChannelRepository
	models   *repo.ModelRepository
	events   *repo.EventRepository
	conc     *ConcurrencyService
	up       *upstream.Client
	secret   []byte
}

func NewChannelService(channels *repo.ChannelRepository, models *repo.ModelRepository, events *repo.EventRepository, conc *ConcurrencyService, up *upstream.Client, secret string) *ChannelService {
	sum := sha256.Sum256([]byte("image2api-channel-keys|" + secret))
	return &ChannelService{channels: channels, models: models, events: events, conc: conc, up: up, secret: sum[:]}
}

// ChannelView is the admin list row: local stats + bound model names + a live
// upstream balance probe (nil when the upstream doesn't implement /v1/balance
// or the probe failed).
type ChannelView struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	BaseURL     string   `json:"base_url"`
	Enabled     bool     `json:"enabled"`
	Concurrency int      `json:"concurrency"`
	Weight      int      `json:"weight"`
	Models      []string `json:"models"`
	// RunningCount 运行中 = Redis 并发槽位实时计数（与调度器同源）；
	// FailCount 失败数 = event_logs 实时聚合（channel 数少，无需预计算）。
	RunningCount    int64   `json:"running_count"`
	FailCount       int64   `json:"fail_count"`
	SuccessTotal    int64   `json:"success_total"`
	UsedCredits     float64 `json:"used_credits"`
	UpstreamBalance *int64  `json:"upstream_balance"`
	LastUsedAt      *int64  `json:"last_used_at"`
	CreatedAt       int64   `json:"created_at"`
	UpdatedAt       int64   `json:"updated_at"`
}

func (s *ChannelService) List(ctx context.Context) ([]ChannelView, error) {
	items, err := s.channels.List(ctx)
	if err != nil {
		return nil, err
	}
	fails, _ := s.events.FailedByAccount(ctx)
	out := make([]ChannelView, len(items))
	var wg sync.WaitGroup
	for i, ch := range items {
		out[i] = ChannelView{
			ID:           ch.ID,
			Name:         ch.Name,
			BaseURL:      ch.BaseURL,
			Enabled:      ch.Enabled,
			Concurrency:  ch.Concurrency,
			Weight:       ch.Weight,
			RunningCount: int64(s.conc.Count(ctx, "conc:c:"+ch.ID)),
			FailCount:    fails[ch.ID],
			SuccessTotal: ch.SuccessTotal,
			UsedCredits:  ch.UsedCredits,
			CreatedAt:    ch.CreatedAt.Unix(),
			UpdatedAt:    ch.UpdatedAt.Unix(),
		}
		if ch.LastUsedAt != nil {
			t := ch.LastUsedAt.Unix()
			out[i].LastUsedAt = &t
		}
		if ids, err := s.channels.ModelIDsByChannel(ctx, ch.ID); err == nil {
			names := make([]string, 0, len(ids))
			for _, id := range ids {
				if m, err := s.models.Get(ctx, id); err == nil {
					names = append(names, m.EffectiveName())
				} else {
					names = append(names, id)
				}
			}
			out[i].Models = names
		}
		if key := s.decrypt(ch.APIKeyEnc); key != "" {
			wg.Add(1)
			go func(i int, ch model.Channel, key string) {
				defer wg.Done()
				bctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
				defer cancel()
				if bal, err := s.up.Balance(bctx, ch.BaseURL, key); err == nil {
					out[i].UpstreamBalance = bal
				}
			}(i, ch, key)
		}
	}
	wg.Wait()
	return out, nil
}

// SaveChannelDto is the admin create/update payload. ApiKey empty or the mask
// placeholder keeps the existing key on update; required on create.
type SaveChannelDto struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	BaseURL     string `json:"base_url"`
	APIKey      string `json:"api_key"`
	Enabled     bool   `json:"enabled"`
	Concurrency int    `json:"concurrency"`
	Weight      int    `json:"weight"`
}

// Save upserts a channel then auto-syncs its upstream models (same semantics
// as vivid: upstream /v1/models is the truth). The returned warning is a
// non-fatal sync message — "" means fully synced.
func (s *ChannelService) Save(ctx context.Context, d SaveChannelDto) (*model.Channel, string, error) {
	name := strings.TrimSpace(d.Name)
	base := strings.TrimRight(strings.TrimSpace(d.BaseURL), "/")
	if base == "" {
		return nil, "", errors.New("base_url required")
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		return nil, "", errors.New("base_url must start with http:// or https://")
	}
	if d.Concurrency < 0 || d.Concurrency > math.MaxInt32 {
		return nil, "", errors.New("并发数需在 0-2147483647 之间（0 = 不限制）")
	}
	weight := d.Weight
	if weight < 1 {
		weight = 1
	}
	if d.ID == "" {
		if strings.TrimSpace(d.APIKey) == "" {
			return nil, "", errors.New("api_key required")
		}
		enc, err := s.encrypt(d.APIKey)
		if err != nil {
			return nil, "", err
		}
		ch := &model.Channel{
			ID:          "ch-" + randomUpper(10),
			Name:        name,
			BaseURL:     base,
			APIKeyEnc:   enc,
			Enabled:     d.Enabled,
			Concurrency: d.Concurrency,
			Weight:      weight,
		}
		if ch.Name == "" {
			ch.Name = base
		}
		if err := s.channels.Create(ctx, ch); err != nil {
			return nil, "", err
		}
		return ch, syncWarn(s.syncChannelModels(ctx, ch.ID)), nil
	}
	patch := map[string]any{
		"name":        name,
		"base_url":    base,
		"enabled":     d.Enabled,
		"concurrency": d.Concurrency,
		"weight":      weight,
	}
	if key := strings.TrimSpace(d.APIKey); key != "" && !strings.Contains(key, "•") && !strings.Contains(key, "*") {
		enc, err := s.encrypt(key)
		if err != nil {
			return nil, "", err
		}
		patch["api_key_enc"] = enc
	}
	ch, err := s.channels.Update(ctx, d.ID, patch)
	if err != nil {
		return nil, "", err
	}
	return ch, syncWarn(s.syncChannelModels(ctx, d.ID)), nil
}

// syncWarn folds the sync error into the save-path warning (vivid parity: a
// failed upstream fetch degrades to a non-fatal warning instead of blocking
// the channel save).
func syncWarn(warn string, err error) string {
	if err != nil {
		return err.Error()
	}
	return warn
}

// SyncModels manually triggers a full upstream-model sync for a saved channel
// (same truth semantics as the save path). Unlike Save, an unreachable upstream
// or empty model list is a hard error, not a warning.
func (s *ChannelService) SyncModels(ctx context.Context, channelID string) (string, error) {
	if _, err := s.channels.Get(ctx, strings.TrimSpace(channelID)); err != nil {
		return "", err
	}
	warn, err := s.syncChannelModels(ctx, channelID)
	if err != nil {
		return "", err
	}
	if warn != "" {
		return warn, nil
	}
	return "已同步上游模型", nil
}

// syncChannelModels runs after Save: upstream /v1/models is the truth — every
// sellable upstream model is upserted locally (alias = upstream id) and bound;
// bindings on this channel not in the upstream list are removed, and orphan
// local models are deleted. An unreachable upstream or empty list is an error
// (the save path degrades it to a warning); warn carries non-fatal skips.
func (s *ChannelService) syncChannelModels(ctx context.Context, channelID string) (string, error) {
	ch, err := s.channels.Get(ctx, channelID)
	if err != nil {
		return "", fmt.Errorf("模型同步失败：%w", err)
	}
	key := s.decrypt(ch.APIKeyEnc)
	if key == "" {
		return "", errors.New("模型同步失败：无法解密上游密钥")
	}
	fctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	models, err := s.up.Models(fctx, ch.BaseURL, key)
	if err != nil {
		return "", fmt.Errorf("模型同步失败：%w", err)
	}
	if len(models) == 0 {
		return "", errors.New("上游未返回任何模型，已跳过同步")
	}
	specs := make([]ChannelModelSpec, 0, len(models))
	upstreamIDs := make([]string, 0, len(models))
	var skipped []string
	for _, m := range models {
		spec, serr := normalizeRemoteModel(m)
		if serr != nil {
			skipped = append(skipped, m.ID+"："+serr.Error())
			continue
		}
		specs = append(specs, spec)
		upstreamIDs = append(upstreamIDs, spec.ID)
	}
	if len(upstreamIDs) == 0 {
		return "", fmt.Errorf("上游模型均规格异常，已跳过同步：%s", strings.Join(skipped, "；"))
	}
	// 同步前记录将被解绑的模型，用于同步结果提示（上游已移除，不再静默消失）。
	upstreamSet := make(map[string]bool, len(upstreamIDs))
	for _, id := range upstreamIDs {
		upstreamSet[id] = true
	}
	stale := make([]string, 0)
	if bound, berr := s.channels.UpstreamModelMap(ctx, channelID); berr == nil {
		for localID, upID := range bound {
			effective := upID
			if effective == "" {
				effective = localID
			}
			if !upstreamSet[effective] {
				stale = append(stale, localID)
			}
		}
	}
	slices.Sort(stale)
	if _, err := s.ImportModels(ctx, channelID, specs, nil); err != nil {
		return "", fmt.Errorf("模型同步失败：%w", err)
	}
	if err := s.channels.UnbindExcept(ctx, channelID, upstreamIDs); err != nil {
		return "", fmt.Errorf("模型同步失败：%w", err)
	}
	if orphans, oerr := s.channels.OrphanModelIDs(ctx); oerr == nil {
		for _, mid := range orphans {
			_, _ = s.models.Delete(ctx, mid)
		}
	}
	notes := make([]string, 0, 2)
	if len(stale) > 0 {
		notes = append(notes, fmt.Sprintf("上游已移除模型：%s", strings.Join(stale, "、")))
	}
	if len(skipped) > 0 {
		notes = append(notes, fmt.Sprintf("跳过 %d 个异常项：%s", len(skipped), strings.Join(skipped, "；")))
	}
	return strings.Join(notes, "；"), nil
}

// normalizeRemoteModel validates an upstream /v1/models item into an import
// spec (alias = upstream id).
func normalizeRemoteModel(m upstream.RemoteModel) (ChannelModelSpec, error) {
	spec := ChannelModelSpec{
		ID:              m.ID,
		Kind:            m.Kind,
		Qualities:       m.Qualities,
		Duration:        m.Duration,
		RefImages:       m.RefImages,
		RefVideos:       m.RefVideos,
		RefAudios:       m.RefAudios,
		RefVideoSeconds: m.RefVideoSeconds,
		RefAudioSeconds: m.RefAudioSeconds,
	}
	if err := validateSpecBasics(&spec); err != nil {
		return spec, err
	}
	if err := validateSpecDuration(spec.Kind, spec.Duration); err != nil {
		return spec, err
	}
	return spec, nil
}

// validateSpecBasics normalizes + validates the non-duration spec fields —
// the same checks vivid's normalizeUpstreamModel applies on import.
func validateSpecBasics(spec *ChannelModelSpec) error {
	spec.ID = strings.TrimSpace(spec.ID)
	if spec.ID == "" || len(spec.ID) > 64 {
		return errors.New("上游模型标识需为 1-64 字符")
	}
	spec.Kind = strings.ToLower(strings.TrimSpace(spec.Kind))
	switch spec.Kind {
	case "image", "video", "text":
	default:
		return fmt.Errorf("仅支持 image / video / text 模型（收到 %q）", spec.Kind)
	}
	qualities, err := normalizeQualities(spec.Qualities)
	if err != nil {
		return err
	}
	if len(qualities) == 0 {
		return errors.New("模型没有清晰度档位")
	}
	spec.Qualities = qualities
	for _, v := range []struct {
		name string
		n    int64
	}{{"参考图", spec.RefImages}, {"参考视频", spec.RefVideos}, {"参考音频", spec.RefAudios}} {
		if v.n < 0 || v.n > 99 {
			return fmt.Errorf("%s上限需在 0-99 之间", v.name)
		}
	}
	if spec.RefVideoSeconds < 0 {
		spec.RefVideoSeconds = 0
	}
	if spec.RefAudioSeconds < 0 {
		spec.RefAudioSeconds = 0
	}
	return nil
}

// normalizeQualities trims, rejects blanks/over-16-char labels, dedupes and
// caps the tier list at 12 — order is the upstream's.
func normalizeQualities(in []string) ([]string, error) {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, q := range in {
		q = strings.TrimSpace(q)
		if q == "" || len(q) > 16 {
			return nil, errors.New("清晰度档位需为 1-16 字符且不能为空")
		}
		if !seen[q] {
			seen[q] = true
			out = append(out, q)
		}
	}
	if len(out) > 12 {
		return nil, errors.New("清晰度档位最多 12 个")
	}
	return out, nil
}

// validateSpecDuration enforces the vivid duration rules: only video models
// read the duration field (image/text ignore it), and video must declare one —
// options = 1-12 discrete seconds (each 1-3600), range = 1 ≤ min ≤ max ≤ 3600.
func validateSpecDuration(kind string, d *upstream.RemoteDuration) error {
	if kind != "video" {
		return nil
	}
	if d == nil {
		return errors.New("视频模型缺少时长能力描述")
	}
	switch d.Mode {
	case "options":
		if len(d.Options) == 0 || len(d.Options) > 12 {
			return errors.New("可选时长需为 1-12 个")
		}
		for _, v := range d.Options {
			if v < 1 || v > 3600 {
				return errors.New("可选时长需在 1-3600 秒之间")
			}
		}
		// vivid normalizeDuration 同款：离散档去重并按秒数升序落库。
		slices.Sort(d.Options)
		d.Options = slices.Compact(d.Options)
	case "range":
		minV, maxV := derefInt64(d.Min), derefInt64(d.Max)
		if minV < 1 || maxV > 3600 || minV > maxV {
			return errors.New("时长范围需满足 1 ≤ 最小 ≤ 最大 ≤ 3600")
		}
	default:
		return errors.New("时长模式仅支持 options / range")
	}
	return nil
}

func derefInt64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// Delete removes a channel, its bindings, and any local model that ends up
// bound to no channel at all (same semantics as vivid).
func (s *ChannelService) Delete(ctx context.Context, id string) error {
	modelIDs, _ := s.channels.ModelIDsByChannel(ctx, id)
	if err := s.channels.DeleteBindingsByChannel(ctx, id); err != nil {
		return err
	}
	res := 0
	if n, err := s.channels.Delete(ctx, id); err != nil {
		return err
	} else {
		res = int(n)
	}
	if res == 0 {
		return gorm.ErrRecordNotFound
	}
	for _, mid := range modelIDs {
		rest, _ := s.channels.ChannelIDsByModel(ctx, mid)
		if len(rest) == 0 {
			_, _ = s.models.Delete(ctx, mid)
		}
	}
	return nil
}

// FetchModelsDto resolves credentials for a model fetch: Id uses the stored
// channel's key; otherwise BaseURL+ApiKey preview an unsaved channel.
type FetchModelsDto struct {
	ID      string `json:"id"`
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
}

// FetchModels lists the upstream's sellable models; when a saved channel id is
// given, items already bound to that channel are flagged Bound so the admin UI
// can render them as a bound/unbound toggle.
func (s *ChannelService) FetchModels(ctx context.Context, d FetchModelsDto) ([]upstream.RemoteModel, error) {
	base, key, err := s.resolveCreds(ctx, d.ID, d.BaseURL, d.APIKey)
	if err != nil {
		return nil, err
	}
	items, err := s.up.Models(ctx, base, key)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(d.ID) != "" && len(items) > 0 {
		upstreamSet := make(map[string]struct{}, len(items))
		for _, m := range items {
			upstreamSet[m.ID] = struct{}{}
		}
		if bound, berr := s.channels.UpstreamModelMap(ctx, d.ID); berr == nil && len(bound) > 0 {
			// bound 是 localID→upstream_model；生效上游标识为 upstream_model 空时
			// 回退 localID（与 UnbindExcept 的 COALESCE 同口径）。
			boundEffective := make(map[string]string, len(bound))
			for localID, upID := range bound {
				effective := upID
				if effective == "" {
					effective = localID
				}
				boundEffective[effective] = localID
			}
			for i := range items {
				if _, ok := boundEffective[items[i].ID]; ok {
					items[i].Bound = true
				}
			}
			// 本渠道已绑定、但上游已不再提供：随列表返回 missing 项，前端单列
			// 「上游已移除」区勾选清理（vivid parity）。上游空清单已在上方拦截，
			// 不会把整批绑定误判为移除。
			for effective, localID := range boundEffective {
				if _, ok := upstreamSet[effective]; ok {
					continue
				}
				m, gerr := s.models.GetAny(ctx, localID)
				if gerr != nil || m == nil {
					continue
				}
				items = append(items, missingRemoteModel(m, effective))
			}
		}
	}
	return items, nil
}

// missingRemoteModel 已绑定但上游已移除的本地模型 → 同步弹窗待清理项。
// ID 取上游标识（解绑/清理的定位键），Alias 回填本地上架名便于展示（同 vivid
// missingModelSpec）。
func missingRemoteModel(m *model.ModelConfig, upstreamID string) upstream.RemoteModel {
	item := upstream.RemoteModel{
		ID:              upstreamID,
		Kind:            m.Type,
		Qualities:       repo.JSONStrings(m.Resolutions),
		RefImages:       int64(m.MaxReferenceImages),
		RefVideos:       int64(m.MaxReferenceVideos),
		RefAudios:       int64(m.MaxReferenceAudios),
		RefVideoSeconds: int64(m.MaxRefVideoSeconds),
		RefAudioSeconds: int64(m.MaxRefAudioSeconds),
		Bound:           true,
		Missing:         true,
	}
	if m.ID != upstreamID {
		item.Alias = m.ID
	}
	if m.Type == "video" {
		if durs := repo.JSONStrings(m.Durations); len(durs) > 0 {
			opts := make([]int64, 0, len(durs))
			for _, d := range durs {
				opts = append(opts, int64(parseDurationSeconds(d)))
			}
			item.Duration = &upstream.RemoteDuration{Mode: "options", Options: opts}
		} else if m.DurationMin > 0 || m.DurationMax > 0 {
			lo, hi := int64(m.DurationMin), int64(m.DurationMax)
			item.Duration = &upstream.RemoteDuration{Mode: "range", Min: &lo, Max: &hi}
		}
	}
	return item
}

// PurgeOrphanModels sweeps model_configs rows left over from the provider era:
// an unbound model can never be routed, so any row that didn't come through a
// channel import (provider != "channel") is deleted at startup. Channel-typed
// orphans keep their pricing config for a later rebind.
func (s *ChannelService) PurgeOrphanModels(ctx context.Context) (int, error) {
	ids, err := s.channels.OrphanModelIDs(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		m, gerr := s.models.GetAny(ctx, id)
		if gerr != nil || m == nil || m.Provider == "channel" {
			continue
		}
		// provider 时代残留行没有复活路径，直接物理删除，不留软删垃圾。
		if _, derr := s.models.DeleteHard(ctx, id); derr == nil {
			n++
		}
	}
	return n, nil
}

// ChannelModelSpec is one model the admin ticks for import (same shape as the
// upstream /v1/models item plus an optional local alias).
type ChannelModelSpec struct {
	ID              string                   `json:"id"`
	Alias           string                   `json:"alias"`
	Kind            string                   `json:"kind"`
	Qualities       []string                 `json:"qualities"`
	Duration        *upstream.RemoteDuration `json:"duration,omitempty"`
	RefImages       int64                    `json:"refImages"`
	RefVideos       int64                    `json:"refVideos"`
	RefAudios       int64                    `json:"refAudios"`
	RefVideoSeconds int64                    `json:"refVideoSeconds,omitempty"`
	RefAudioSeconds int64                    `json:"refAudioSeconds,omitempty"`
}

func (s *ChannelService) resolveCreds(ctx context.Context, id, base, key string) (string, string, error) {
	if strings.TrimSpace(id) != "" {
		ch, err := s.channels.Get(ctx, id)
		if err != nil {
			return "", "", err
		}
		return strings.TrimRight(ch.BaseURL, "/"), s.decrypt(ch.APIKeyEnc), nil
	}
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" || strings.TrimSpace(key) == "" {
		return "", "", errors.New("id or base_url+api_key required")
	}
	return base, strings.TrimSpace(key), nil
}

// ImportResult tallies what one import pass did: models created / spec-updated,
// bindings removed because the upstream dropped the model, and orphan local
// models soft-deleted afterwards.
type ImportResult struct {
	Created int
	Updated int
	Removed int
	Cleaned int
}

// ImportModels creates/updates local model rows for the ticked specs and binds
// them to the channel; removeMissing 中的上游标识同步解绑，失去全部渠道的模型
// 软删（vivid 同款）。Pricing stays whatever the local row already has
// (empty for new rows — admin prices them in 模型管理). An existing row whose
// spec already matches the upstream is neither counted nor rewritten.
func (s *ChannelService) ImportModels(ctx context.Context, channelID string, specs []ChannelModelSpec, removeMissing []string) (ImportResult, error) {
	var res ImportResult
	ch, err := s.channels.Get(ctx, channelID)
	if err != nil {
		return res, err
	}
	if len(specs) > 50 {
		return res, errors.New("单次最多导入 50 个模型")
	}
	removeMissing, err = normalizeRemoveMissing(removeMissing)
	if err != nil {
		return res, err
	}
	seenAliases := make(map[string]string, len(specs)) // localID → 上游 id，别名冲突当场拒绝
	selectedUpstream := make(map[string]bool, len(specs))
	for _, spec := range specs {
		if verr := validateSpecBasics(&spec); verr != nil {
			return res, fmt.Errorf("模型 %s：%w", strings.TrimSpace(spec.ID), verr)
		}
		upID := spec.ID
		if verr := validateSpecDuration(spec.Kind, spec.Duration); verr != nil {
			return res, fmt.Errorf("模型 %s：%w", upID, verr)
		}
		alias := strings.TrimSpace(spec.Alias)
		if alias == upID {
			return res, fmt.Errorf("「%s」别名不能与上游模型同名，留空即可", upID)
		}
		if len(alias) > 64 {
			return res, fmt.Errorf("模型 %s：别名需为 1-64 字符", upID)
		}
		localID := alias
		if localID == "" {
			localID = upID
		}
		if prev, dup := seenAliases[localID]; dup && prev != upID {
			return res, fmt.Errorf("别名 %s 被多个上游模型复用", localID)
		}
		seenAliases[localID] = upID
		selectedUpstream[upID] = true
		// GetAny: 软删行也纳入——重导同一模型时复活原行，计数/定价不丢。
		existing, gerr := s.models.GetAny(ctx, localID)
		if gerr != nil && !errors.Is(gerr, gorm.ErrRecordNotFound) {
			existing = nil
		}
		if existing != nil && existing.Type != "" && spec.Kind != "" && existing.Type != spec.Kind {
			return res, fmt.Errorf("模型 %s 已存在且类型不同（%s）", localID, existing.Type)
		}
		var local *model.ModelConfig
		if existing != nil && existing.ID == localID {
			local = existing
		}
		switch {
		case local == nil:
			patch := modelPatchFromSpec(spec, nil)
			local = &model.ModelConfig{
				ID:        localID,
				Name:      localID,
				Type:      spec.Kind,
				Provider:  "channel",
				Ratios:    jsonArray([]string{"16:9"}),
				Prices:    datatypes.JSONMap{},
				CreatedAt: time.Now(),
			}
			applySpec(local, patch)
			if err := s.models.Create(ctx, local); err != nil {
				return res, fmt.Errorf("model %s: %w", localID, err)
			}
			res.Created++
		case local.DeletedAt.Valid || !modelSpecUnchanged(local, spec):
			// 规格有变化（或软删行复活）才算“更新”；原样重导不打扰定价行。
			patch := modelPatchFromSpec(spec, local)
			if local.DeletedAt.Valid {
				patch["deleted_at"] = nil // revive
			}
			if _, err := s.models.UpdateAny(ctx, localID, patch); err != nil {
				return res, fmt.Errorf("model %s: %w", localID, err)
			}
			res.Updated++
		}
		if err := s.channels.Bind(ctx, ch.ID, localID, upID); err != nil {
			return res, err
		}
	}
	// 同一上游标识既被勾选导入又在清理列表时以导入为准，避免刚绑定就被解绑。
	removeMissing = slices.DeleteFunc(removeMissing, func(upstreamID string) bool {
		return selectedUpstream[upstreamID]
	})
	for _, upstreamID := range removeMissing {
		n, derr := s.channels.UnbindByUpstream(ctx, ch.ID, upstreamID)
		if derr != nil {
			return res, fmt.Errorf("channel: unlink model %s failed: %w", upstreamID, derr)
		}
		res.Removed += int(n)
	}
	// 顺手清掉无渠道模型（vivid 同款）：这类模型无法派单，只会在前台露出一个
	// 下单必失败的入口。软删保留历史计数与定价，重导即复活。
	orphans, oerr := s.channels.OrphanModelIDs(ctx)
	if oerr != nil {
		return res, fmt.Errorf("channel: orphan scan failed: %w", oerr)
	}
	for _, mid := range orphans {
		if _, derr := s.models.Delete(ctx, mid); derr != nil {
			return res, fmt.Errorf("channel: delete orphan model %s failed: %w", mid, derr)
		}
		res.Cleaned++
	}
	return res, nil
}

// normalizeRemoveMissing 清理列表去空去重 + 长度校验；空数组 = 本次不清理。
func normalizeRemoveMissing(in []string) ([]string, error) {
	if len(in) > 200 {
		return nil, errors.New("单次最多清理 200 个模型")
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if len(id) > 64 {
			return nil, errors.New("上游模型标识需为 1-64 字符")
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

// ImportSummary renders the post-import result line (vivid parity):
// "新增 N 个模型、更新 M 个模型、移除 K 个上游已移除模型、清理 J 个无渠道模型"，
// all-unchanged → "所有模型均已是最新版本".
func ImportSummary(res ImportResult) string {
	parts := make([]string, 0, 4)
	if res.Created > 0 {
		parts = append(parts, fmt.Sprintf("新增 %d 个模型", res.Created))
	}
	if res.Updated > 0 {
		parts = append(parts, fmt.Sprintf("更新 %d 个模型", res.Updated))
	}
	if res.Removed > 0 {
		parts = append(parts, fmt.Sprintf("移除 %d 个上游已移除模型", res.Removed))
	}
	// Cleaned 含刚解绑的模型；扣除后才是原本就无渠道的存量脏数据。
	if extra := res.Cleaned - res.Removed; extra > 0 {
		parts = append(parts, fmt.Sprintf("清理 %d 个无渠道模型", extra))
	}
	if len(parts) == 0 {
		return "所有模型均已是最新版本"
	}
	return strings.Join(parts, "、")
}

// modelSpecUnchanged reports whether the stored row already matches the
// upstream spec field-for-field — only a mismatch counts as an "update".
func modelSpecUnchanged(m *model.ModelConfig, spec ChannelModelSpec) bool {
	if !strSlicesEqual(repo.JSONStrings(m.Resolutions), spec.Qualities) {
		return false
	}
	if int64(m.MaxReferenceImages) != spec.RefImages ||
		int64(m.MaxReferenceVideos) != spec.RefVideos ||
		int64(m.MaxReferenceAudios) != spec.RefAudios ||
		int64(m.MaxRefVideoSeconds) != spec.RefVideoSeconds ||
		int64(m.MaxRefAudioSeconds) != spec.RefAudioSeconds {
		return false
	}
	// The derived fields the patch writes when refs are accepted.
	if spec.RefImages+spec.RefVideos+spec.RefAudios > 0 {
		if m.ReferenceMode != "asset" || m.ImageToImage != (spec.RefImages > 0) {
			return false
		}
	}
	if spec.Kind == "video" && spec.Duration != nil {
		switch spec.Duration.Mode {
		case "options":
			want := make([]string, 0, len(spec.Duration.Options))
			for _, s := range spec.Duration.Options {
				want = append(want, fmt.Sprintf("%ds", s))
			}
			if !strSlicesEqual(repo.JSONStrings(m.Durations), want) ||
				m.DurationMin != 0 || m.DurationMax != 0 {
				return false
			}
		case "range":
			if len(repo.JSONStrings(m.Durations)) != 0 ||
				m.DurationMin != int(derefInt64(spec.Duration.Min)) ||
				m.DurationMax != int(derefInt64(spec.Duration.Max)) {
				return false
			}
		}
	}
	return true
}

func strSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// modelPatchFromSpec maps an upstream model spec onto model_configs columns.
// Prices/alias are intentionally untouched on update so admin pricing survives
// re-import.
func modelPatchFromSpec(spec ChannelModelSpec, existing *model.ModelConfig) map[string]any {
	patch := map[string]any{
		"type":                  spec.Kind,
		"resolutions":           jsonArray(spec.Qualities),
		"max_reference_images":  spec.RefImages,
		"max_reference_videos":  spec.RefVideos,
		"max_reference_audios":  spec.RefAudios,
		"max_ref_video_seconds": spec.RefVideoSeconds,
		"max_ref_audio_seconds": spec.RefAudioSeconds,
	}
	if spec.RefImages+spec.RefVideos+spec.RefAudios > 0 {
		patch["reference_mode"] = "asset"
		patch["image_to_image"] = spec.RefImages > 0
	}
	// 时长只对 video 生效（image/text 无视上游 duration 字段，同 vivid）。
	if d := spec.Duration; d != nil && spec.Kind == "video" {
		switch d.Mode {
		case "options":
			opts := make([]string, 0, len(d.Options))
			for _, s := range d.Options {
				opts = append(opts, fmt.Sprintf("%ds", s))
			}
			patch["durations"] = jsonArray(opts)
			patch["duration_min"], patch["duration_max"] = int64(0), int64(0)
		case "range":
			patch["durations"] = jsonArray([]string{})
			patch["duration_min"], patch["duration_max"] = derefInt64(d.Min), derefInt64(d.Max)
		}
	}
	return patch
}

func applySpec(m *model.ModelConfig, patch map[string]any) {
	if v, ok := patch["resolutions"]; ok {
		m.Resolutions = datatypes.JSON(mustJSON(v))
	}
	if v, ok := patch["durations"]; ok {
		m.Durations = datatypes.JSON(mustJSON(v))
	}
	if v, ok := patch["duration_min"]; ok {
		m.DurationMin = int(v.(int64))
	}
	if v, ok := patch["duration_max"]; ok {
		m.DurationMax = int(v.(int64))
	}
	m.MaxReferenceImages = int(specInt(patch, "max_reference_images"))
	m.MaxReferenceVideos = int(specInt(patch, "max_reference_videos"))
	m.MaxReferenceAudios = int(specInt(patch, "max_reference_audios"))
	m.MaxRefVideoSeconds = int(specInt(patch, "max_ref_video_seconds"))
	m.MaxRefAudioSeconds = int(specInt(patch, "max_ref_audio_seconds"))
	if v, ok := patch["reference_mode"].(string); ok {
		m.ReferenceMode = v
	}
	if v, ok := patch["image_to_image"].(bool); ok {
		m.ImageToImage = v
	}
}

func specInt(patch map[string]any, key string) int64 {
	switch v := patch[key].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	default:
		return 0
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// ChannelsForModel returns enabled channels bound to the model with their
// upstream model names — dispatch order is decided by the caller.
func (s *ChannelService) ChannelsForModel(ctx context.Context, modelID string) ([]repo.ChannelWithUpstream, error) {
	return s.channels.ForModel(ctx, modelID)
}

// ChannelsForModelAnyState includes disabled channels (admin pin tests).
func (s *ChannelService) ChannelsForModelAnyState(ctx context.Context, modelID string) ([]repo.ChannelWithUpstream, error) {
	return s.channels.ForModelAnyState(ctx, modelID)
}

// Decrypt exposes the upstream key for dispatch.
// Get loads one channel row by id (resume path needs the owning channel).
func (s *ChannelService) Get(ctx context.Context, id string) (*model.Channel, error) {
	return s.channels.Get(ctx, id)
}

func (s *ChannelService) Decrypt(ch model.Channel) string { return s.decrypt(ch.APIKeyEnc) }

// Upstream returns the shared protocol client (dispatch needs it for
// UploadRef/Generate/Download; admin handlers for balance probes).
func (s *ChannelService) Upstream() *upstream.Client { return s.up }

// BumpSuccess forwards local stats updates to the repo.
func (s *ChannelService) BumpSuccess(ctx context.Context, channelID string, credits float64) {
	_ = s.channels.BumpSuccess(ctx, channelID, credits)
}

// --- AES-GCM key encryption ---

const encPrefix = "enc:v1:"

func (s *ChannelService) encrypt(plain string) (string, error) {
	block, err := aes.NewCipher(s.secret)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	return encPrefix + base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte(plain), nil)), nil
}

func (s *ChannelService) decrypt(stored string) string {
	if !strings.HasPrefix(stored, encPrefix) {
		return stored // plaintext rows (e.g. seeded by hand)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, encPrefix))
	if err != nil {
		return ""
	}
	block, err := aes.NewCipher(s.secret)
	if err != nil {
		return ""
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return ""
	}
	if len(raw) < gcm.NonceSize() {
		return ""
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return ""
	}
	return string(plain)
}
