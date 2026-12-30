// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ztpTempSuffix is what the ZTP script appends to a file it is about to install.
const ztpTempSuffix = ".sonic-operator-ztp"

func itemPaths() []string {
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = item.path
	}
	return out
}

// image is the name of the running SONiC image as sonic-installer lists it. It is
// only for messages.
func (m *Migration) image() string {
	data, _ := os.ReadFile(m.p("/etc/sonic/sonic_version.yml"))
	for line := range strings.Lines(string(data)) {
		if v, ok := strings.CutPrefix(line, "build_version:"); ok {
			return "SONiC-OS-" + strings.Trim(strings.TrimSpace(v), `'"`)
		}
	}
	return "unknown"
}

// markInstallation writes a new installationFile and returns its content.
func (m *Migration) markInstallation() (string, error) {
	id := rand.Text()
	return id, m.writeFile(installationFile, []byte(id+"\n"), 0o600)
}

// sameInstallation refuses to go on in another SONiC image than the one the
// migration was started in.
func (m *Migration) sameInstallation(st *state) error {
	data, err := m.readPrivate(installationFile)
	if err != nil {
		return err
	}
	if st.Installation != "" && strings.TrimSpace(string(data)) == st.Installation {
		return nil
	}
	return fmt.Errorf("the migration (phase %s in %s) was started in the SONiC image %s, and this is another image (%s), or SONiC was installed again: the units and binaries of the old agent are not here. Nothing was changed. "+
		"Boot the image of the migration ('sonic-installer list', 'sonic-installer set-default %s', reboot) and run this command there. If it is gone, reinstall SONiC through ONIE (docs/usage/provisioning.md, 'If the SONiC image changes')",
		st.Phase, StateFile, st.Image, m.image(), st.Image)
}

// marker is the content of MarkerFile. Only its existence matters to the ZTP
// script.
type marker struct {
	From  string `json:"migratedFrom"`
	Image string `json:"image"`
}

func (m *Migration) writeMarker(st *state) error {
	data, err := json.Marshal(marker{From: "sonic-operator-agent " + FromVersion, Image: st.Image})
	if err != nil {
		return err
	}
	return m.writeFile(MarkerFile, append(data, '\n'), 0o600)
}

// migrated reports whether a migration is complete, also when StateDir was
// removed since.
func (m *Migration) migrated(st *state) bool {
	if st != nil {
		return st.Phase == phaseMigrated
	}
	return m.exists(MarkerFile)
}

// migratedImage names the image in which the switch was migrated.
func (m *Migration) migratedImage() string {
	var have marker
	data, err := m.readPrivate(MarkerFile)
	if err != nil || json.Unmarshal(data, &have) != nil || have.Image == "" {
		return "unknown"
	}
	return have.Image
}

// oldAgentIsBack refuses if the old agent is on a switch that was migrated.
func (m *Migration) oldAgentIsBack() error {
	for _, path := range []string{AgentUnitFile, AgentBinary} {
		if !m.exists(path) {
			continue
		}
		here, there := m.image(), m.migratedImage()
		stop := "Stop it now ('systemctl disable --now " + agentUnit + "'): the journals on /host are not its own any more. "
		if here == there {
			return fmt.Errorf("the old agent was migrated, but %s exists: somebody installed it again. Nothing was changed. %sThen find out who installed it, and remove it or reinstall SONiC through ONIE", path, stop)
		}
		return fmt.Errorf("the old agent was migrated in the SONiC image %s, and %s exists in this image (%s): the switch booted another image, which still has the old agent. Nothing was changed. %s"+
			"Then boot the image of the migration ('sonic-installer set-default %s', reboot). If the switch has to stay on this image, reinstall SONiC through ONIE", there, path, here, stop, there)
	}
	return nil
}

// reportMigrated says what comes next on a switch whose old agent is off, or
// refuses if it is there again.
func (m *Migration) reportMigrated(st *state) error {
	if err := m.oldAgentIsBack(); err != nil {
		return err
	}
	data, err := m.readPrivate(clientFile)
	if err != nil {
		return fmt.Errorf("the old agent is migrated, but whether the switchlet has enrolled is unknown: %w", err)
	}
	switch {
	case hasCertificate(data):
		m.logf("The old agent is migrated, and the switch has enrolled with the switchlet (%s holds a certificate). Do not raise the provisioning generation of its Switch for the migration again: that revokes the certificate.", clientFile)
		if st != nil {
			m.logf("Once the switch works as it should, also after a reboot, remove %s: it holds the private key of the old agent.", filepath.Dir(StateFile))
		}
	case m.exists(unitDir + switchletUnit):
		m.logf("The old agent is migrated, and the switchlet is installed but has not enrolled yet. Do not raise the provisioning generation again. Next: approve its enrollment request (docs/usage/provisioning.md); see journalctl -u %s if there is none.", switchletUnit)
	default:
		m.logf("The old agent is migrated. %s", ztpNext)
	}
	return nil
}
