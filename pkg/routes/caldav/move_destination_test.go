// Vikunja is a to-do list application to facilitate your life.
// Copyright 2018-present Vikunja and contributors. All rights reserved.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package caldav

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseCalDAVMoveDestinationHeader(t *testing.T) {
	tests := []struct {
		name        string
		destination string
		wantProject int64
		wantUID     string
		wantErr     bool
	}{
		{
			name:        "absolute path with ics",
			destination: "/dav/projects/38/move-uid.ics",
			wantProject: 38,
			wantUID:     "move-uid",
		},
		{
			name:        "absolute URI with host",
			destination: "https://localhost/dav/projects/38/move-uid.ics",
			wantProject: 38,
			wantUID:     "move-uid",
		},
		{
			name:        "absolute URI with configured public host and port",
			destination: "https://vikunja.example:443/dav/projects/9/03067396-dd80-4036-a7b1-bae06ce0c2f0.ics",
			wantProject: 9,
			wantUID:     "03067396-dd80-4036-a7b1-bae06ce0c2f0",
		},
		{
			name:        "percent encoded UID",
			destination: "/dav/projects/38/move%20uid%2Fx.ics",
			wantProject: 38,
			wantUID:     "move uid/x",
		},
		{
			name:        "collection destination keeps no uid",
			destination: "/dav/projects/38/",
			wantProject: 38,
			wantUID:     "",
		},
		{
			name:        "path with query stripped",
			destination: "/dav/projects/38/move-uid.ics?foo=bar",
			wantProject: 38,
			wantUID:     "move-uid",
		},
		{
			name:        "missing header",
			destination: "",
			wantErr:     true,
		},
		{
			name:        "wrong prefix",
			destination: "/other/projects/38/move-uid.ics",
			wantErr:     true,
		},
		{
			name:        "non numeric project",
			destination: "/dav/projects/abc/move-uid.ics",
			wantErr:     true,
		},
		{
			name:        "pseudo project id",
			destination: "/dav/projects/-1/move-uid.ics",
			wantErr:     true,
		},
		{
			name:        "empty uid segment",
			destination: "/dav/projects/38/.ics",
			wantErr:     true,
		},
		{
			name:        "too many segments",
			destination: "/dav/projects/38/sub/move-uid.ics",
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseMoveDestination(tt.destination)
			if tt.wantErr {
				require.Error(t, err)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, tt.wantProject, got.projectID)
			assert.Equal(t, tt.wantUID, got.uid)
		})
	}
}
