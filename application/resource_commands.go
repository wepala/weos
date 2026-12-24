// Copyright (C) 2026 Wepala, LLC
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

package application

import "encoding/json"

type CreateResourceCommand struct {
	TypeSlug string
	Data     json.RawMessage
}

type UpdateResourceCommand struct {
	ID   string
	Data json.RawMessage
	// KeepStatus carries the record's stored status into Data when Data names
	// none. It is for a caller whose request left the status out: an owner or
	// admin may change a member-private record they may not read, so they
	// cannot read the status first and send it back.
	KeepStatus bool
}

type DeleteResourceCommand struct {
	ID string
}
