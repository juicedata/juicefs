/*
 * JuiceFS, Copyright 2026 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package object

import (
	"context"
	"net/url"
	"strings"
)

type TierKey struct{}

const DefaultRestoreDays = 3

type SupportTier interface {
	InitTiers(init Tiers) error
	GetTier(ctx context.Context) Tier
}

// InitStorageTiers applies tiers and warns if explicitly configured tiers cannot be set.
func InitStorageTiers(storage ObjectStorage, tiers Tiers) {
	if storage == nil {
		return
	}
	if tierStorage, ok := As[SupportTier](storage); ok {
		if err := tierStorage.InitTiers(tiers); err != nil && hasConfiguredTiers(tiers) {
			logger.Warnf("Set storage tier: %s", err)
		}
	} else if hasConfiguredTiers(tiers) {
		logger.Warnf("Set storage tier: %s", notSupported)
	}
}

func hasConfiguredTiers(tiers Tiers) bool {
	for id, tier := range tiers {
		if id != 0 || tier.Sc != "" || tier.Tag != "" {
			return true
		}
	}
	return false
}

type runtimeTier struct {
	Tier
	encodedTag string
}

type tierStorage struct {
	tiers map[uint8]runtimeTier
}

func (b *tierStorage) GetTier(ctx context.Context) Tier {
	return b.getRuntimeTier(ctx).Tier
}

func (b *tierStorage) getRuntimeTier(ctx context.Context) runtimeTier {
	if id, ok := ctx.Value(TierKey{}).(uint8); ok {
		if t, ok := b.tiers[id]; ok {
			return t
		}
		logger.Warnf("invalid tier id: %d", id)
	}
	return b.tiers[0]
}

func (b *tierStorage) InitTiers(init Tiers) error {
	if init == nil {
		init = NewTiers("")
	}
	tiers := make(map[uint8]runtimeTier, len(init))
	for id, t := range init {
		tier := runtimeTier{Tier: t}
		if t.Tag != "" && !ValidateTag(t.Tag) {
			logger.Warnf("invalid tag %q for tier %d; ignore it", t.Tag, id)
		} else {
			tier.encodedTag = encodeTag(t.Tag)
		}
		tiers[id] = tier
	}
	b.tiers = tiers
	return nil
}

func encodeTag(tag string) string {
	if tag == "" || !ValidateTag(tag) {
		return ""
	}
	parts := strings.SplitN(tag, "=", 2)
	if len(parts) != 2 {
		return ""
	}
	return url.QueryEscape(parts[0]) + "=" + url.QueryEscape(parts[1])
}

type Tier struct {
	ID  uint8  `json:"ID"`
	Sc  string `json:"StorageClass"`
	Tag string `json:"Tag"`
}

func ValidateTag(tag string) bool {
	if tag == "" {
		return true
	}
	if strings.Count(tag, "=") != 1 {
		return false
	}
	parts := strings.SplitN(tag, "=", 2)
	return parts[0] != "" && parts[1] != ""
}

type Tiers map[uint8]Tier

func NewTiers(defaultSc string) Tiers {
	t := make(Tiers)
	t[0] = Tier{
		ID: 0,
		Sc: defaultSc,
	}
	return t
}

func getOrDefaultScValue(v, defaultValue string) string {
	if v == "" {
		return defaultValue
	}
	return v
}
