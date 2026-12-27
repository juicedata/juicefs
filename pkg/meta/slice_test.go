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

package meta

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBuildSlice(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []*slice
		want []Slice
	}{
		{name: "empty"},
		{
			name: "whole chunk",
			in:   []*slice{newSlice(0, 1, ChunkSize, 0, ChunkSize)},
			want: []Slice{{Id: 1, Size: ChunkSize, Len: ChunkSize}},
		},
		{
			name: "adjacent references and explicit zero range",
			in: []*slice{
				newSlice(0, 1, 12, 4, 4),
				newSlice(4, 1, 12, 8, 4),
				newSlice(8, 0, 0, 0, 2),
				newSlice(10, 2, 8, 1, 3),
			},
			want: []Slice{
				{Id: 1, Size: 12, Off: 4, Len: 4},
				{Id: 1, Size: 12, Off: 8, Len: 4},
				{Len: 2},
				{Id: 2, Size: 8, Off: 1, Len: 3},
			},
		},
		{
			name: "leading hole",
			in:   []*slice{newSlice(4, 1, 4, 0, 4)},
			want: []Slice{{Size: 4, Len: 4}, {Id: 1, Size: 4, Len: 4}},
		},
		{
			name: "gap",
			in:   []*slice{newSlice(0, 1, 4, 0, 4), newSlice(8, 2, 4, 0, 4)},
			want: []Slice{{Id: 1, Size: 4, Len: 4}, {Len: 4}, {Id: 2, Size: 4, Len: 4}},
		},
		{
			name: "overwrite after adjacent writes",
			in: []*slice{
				newSlice(0, 1, 8, 0, 8),
				newSlice(8, 2, 4, 0, 4),
				newSlice(2, 3, 4, 0, 4),
			},
			want: []Slice{
				{Id: 1, Size: 8, Len: 2},
				{Id: 3, Size: 4, Len: 4},
				{Id: 1, Size: 8, Off: 6, Len: 2},
				{Id: 2, Size: 4, Len: 4},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, buildSlice(tc.in))
		})
	}
}
