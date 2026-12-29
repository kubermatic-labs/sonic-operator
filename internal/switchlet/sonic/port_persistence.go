// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"fmt"
	"io"
	"os"
)

// savedConfigFile reads the saved startup configuration
// (/etc/sonic/config_db.json), never Redis or the save command's response. It
// runs no command: the switchlet image contains none.
func (m *SonicBackend) savedConfigFile() ([]byte, error) {
	if m.readSavedPortConfig != nil {
		return m.readSavedPortConfig()
	}
	f, err := os.Open("/etc/sonic/config_db.json")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	const maxSize = 32 << 20
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if len(data) > maxSize {
		return nil, fmt.Errorf("saved configuration exceeds size limit")
	}
	return data, err
}
