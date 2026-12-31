// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/kubectlsonic"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
	swtypes "github.com/kubermatic-labs/sonic-operator/internal/switchlet/types"
)

func (b *claimBackend) GetDeviceInfo(ctx context.Context) (*swtypes.SwitchDevice, *swtypes.Status) {
	return commandBackend{b.txBackend}.GetDeviceInfo(ctx)
}

func (b *claimBackend) ImportConfig(_ context.Context, read func()) (*switchcommand.ImportReport, error) {
	if read != nil {
		read()
	}
	return &switchcommand.ImportReport{Objects: []switchcommand.ImportObject{
		{Kind: "VRF", Spec: json.RawMessage(`{"name":"Vrf-red"}`)},
		{Kind: "Port", Spec: json.RawMessage(`{"nativeName":"Ethernet0","mtu":9100}`)},
	}}, nil
}

// rightsRecorder records the rights that a client used: "<verb> <resource>",
// with a "*" after a right in the whole cluster. A refused one is left out.
type rightsRecorder struct {
	client.Client
	used map[string]bool
}

func recordRights(t *testing.T, cfg *envtest.AuthenticatedUser, scheme *runtime.Scheme) *rightsRecorder {
	t.Helper()
	c, err := client.NewWithWatch(cfg.Config(), client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	r := &rightsRecorder{used: map[string]bool{}}
	record := func(verb string, obj runtime.Object, err error) error {
		if apierrors.IsForbidden(err) {
			return err
		}
		gvk, kindErr := c.GroupVersionKindFor(obj)
		if kindErr != nil {
			t.Error(kindErr)
			return err
		}
		gvk.Kind = strings.TrimSuffix(gvk.Kind, "List")
		m, mapErr := c.RESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version)
		if mapErr != nil {
			t.Error(mapErr)
			return err
		}
		right := verb + " " + m.Resource.Resource
		if m.Scope.Name() == "root" {
			right += "*"
		}
		r.used[right] = true
		return err
	}
	r.Client = interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			return record("get", obj, c.Get(ctx, key, obj, opts...))
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			return record("list", list, c.List(ctx, list, opts...))
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			return record("create", obj, c.Create(ctx, obj, opts...))
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			return record("update", obj, c.Update(ctx, obj, opts...))
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			return record("patch", obj, c.Patch(ctx, obj, patch, opts...))
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			return record("delete", obj, c.Delete(ctx, obj, opts...))
		},
	})
	return r
}

func commandDocs(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "usage", "switchcommand.md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// documentedAccess returns the objects of the YAML block that follows marker in
// docs/usage/switchcommand.md, for user instead of alice.
func documentedAccess(t *testing.T, marker, user string) []client.Object {
	t.Helper()
	_, block, ok := strings.Cut(commandDocs(t), "<!-- "+marker+" -->\n```yaml\n")
	block, _, end := strings.Cut(block, "```")
	if !ok || !end {
		t.Fatalf("the docs have no YAML block %s", marker)
	}
	var out []client.Object
	for _, part := range strings.Split(strings.ReplaceAll(block, "alice", user), "---\n") {
		var kind metav1.TypeMeta
		if err := yaml.Unmarshal([]byte(part), &kind); err != nil {
			t.Fatal(err)
		}
		o := map[string]client.Object{"RoleBinding": &rbacv1.RoleBinding{}, "ClusterRole": &rbacv1.ClusterRole{}, "ClusterRoleBinding": &rbacv1.ClusterRoleBinding{}}[kind.Kind]
		if o == nil {
			t.Fatalf("%s: unexpected kind %q", marker, kind.Kind)
		}
		if err := yaml.UnmarshalStrict([]byte(part), o); err != nil {
			t.Fatal(err)
		}
		out = append(out, o)
	}
	return out
}

// documentedRights returns the table of docs/usage/switchcommand.md: for each
// command its rights as rightsRecorder writes them. A verb without a resource is
// for every kind that an import lists.
func documentedRights(t *testing.T) map[string][]string {
	t.Helper()
	_, table, ok := strings.Cut(commandDocs(t), "<!-- command-rights -->\n")
	table, _, end := strings.Cut(table, "\n\n")
	if !ok || !end {
		t.Fatal("the docs have no table of rights")
	}
	var imported []string
	for _, o := range documentedAccess(t, "import-access", "alice") {
		if role, ok := o.(*rbacv1.ClusterRole); ok {
			imported = role.Rules[0].Resources
		}
	}
	code := regexp.MustCompile("`([^`]*)`")
	words := func(s string) []string {
		var out []string
		for _, m := range code.FindAllStringSubmatch(s, -1) {
			out = append(out, m[1])
		}
		return out
	}
	out := map[string][]string{}
	for _, line := range strings.Split(table, "\n")[2:] {
		cells := strings.Split(line, "|")
		if len(cells) != 5 {
			t.Fatalf("row %q", line)
		}
		var rights []string
		for n, scope := range []string{"", "*"} {
			for _, part := range strings.Split(cells[n+2], ";") {
				verbs, resources := words(part), imported
				if strings.Contains(part, " on `") {
					verbs, resources = verbs[:len(verbs)-1], verbs[len(verbs)-1:]
				}
				for _, v := range verbs {
					for _, r := range resources {
						rights = append(rights, v+" "+r+scope)
					}
				}
			}
		}
		slices.Sort(rights)
		for _, command := range words(cells[1]) {
			out[command] = slices.Compact(rights)
		}
	}
	return out
}

// installedCommandRoles returns the ClusterRoles for commands as the documented
// installation, config/default, creates them. Envtest brings kubectl.
func installedCommandRoles(t *testing.T) map[string]*rbacv1.ClusterRole {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), filepath.Join(envtestAssets(), "kubectl"), "kustomize", filepath.Join("..", "..", "..", "config", "default")).Output()
	if err != nil {
		t.Fatalf("kubectl kustomize config/default: %v", err)
	}
	roles := map[string]*rbacv1.ClusterRole{}
	for _, part := range strings.Split(string(out), "\n---\n") {
		role := &rbacv1.ClusterRole{}
		if err := yaml.Unmarshal([]byte(part), &role.TypeMeta); err != nil {
			t.Fatal(err)
		}
		if role.Kind != "ClusterRole" {
			continue
		}
		if err := yaml.UnmarshalStrict([]byte(part), role); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(role.Name, "switchcommand-") {
			roles[role.Name] = role
		}
	}
	return roles
}

// The docs name the roles for commands as the documented installation creates
// them, except where they speak of an earlier release. The admission policies
// name them so too.
func TestDocumentedRoleNames(t *testing.T) {
	if envtestAssets() == "" {
		t.Skip("envtest binaries not found; run make setup-envtest or make test")
	}
	roles := installedCommandRoles(t)
	docs, _, ok := strings.Cut(commandDocs(t), "\n## Upgrading\n")
	if !ok || len(roles) != 5 {
		t.Fatalf("roles %v", slices.Collect(maps.Keys(roles)))
	}
	named := map[string]bool{}
	for _, name := range regexp.MustCompile("[a-z-]*switchcommand-[a-z]+-role").FindAllString(docs, -1) {
		named[name] = true
		if roles[name] == nil {
			t.Errorf("the docs name the role %s, which config/default does not create", name)
		}
	}
	if len(named) != len(roles) {
		t.Errorf("the docs name the roles %v", slices.Sorted(maps.Keys(named)))
	}
	for _, command := range []string{"reboot", "release", "claim"} {
		policy, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "switchcommand-"+command, "policy.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		name := "sonic-operator-switchcommand-" + command + "-role"
		if roles[name] == nil || !strings.Contains(string(policy), "("+name+" with config/default)") {
			t.Errorf("the policy for %s does not name the role %s", command, name)
		}
	}
}

// The ClusterRoles in the docs grant what the table lists for the whole
// cluster, and nothing else.
func TestDocumentedClusterRolesMatchTheTable(t *testing.T) {
	granted := func(marker string) []string {
		t.Helper()
		var out []string
		for _, o := range documentedAccess(t, marker, "alice") {
			role, ok := o.(*rbacv1.ClusterRole)
			if !ok {
				continue
			}
			for _, r := range role.Rules {
				if !slices.Equal(r.APIGroups, []string{api.GroupVersion.Group}) || len(r.ResourceNames)+len(r.NonResourceURLs) > 0 {
					t.Errorf("%s: unexpected rule %+v", marker, r)
				}
				for _, v := range r.Verbs {
					for _, resource := range r.Resources {
						out = append(out, v+" "+resource+"*")
					}
				}
			}
		}
		slices.Sort(out)
		return out
	}
	base := granted("command-access")
	want := map[string]map[string]bool{"command-access": {}, "claim-access": {}, "import-access": {}}
	for command, rights := range documentedRights(t) {
		marker := "command-access"
		if command == "claim" || command == "import" {
			marker = command + "-access"
		}
		for _, r := range rights {
			// The other two come in addition to the access for commands.
			if strings.HasSuffix(r, "*") && (marker == "command-access" || !slices.Contains(base, r)) {
				want[marker][r] = true
			}
		}
	}
	for marker, rights := range want {
		if got, listed := granted(marker), slices.Sorted(maps.Keys(rights)); !slices.Equal(got, listed) {
			t.Errorf("%s grants\n%v, the table lists\n%v", marker, got, listed)
		}
	}
}

// Every command works with the access that docs/usage/switchcommand.md gives for
// it, uses exactly the rights that its table lists, and is refused with a
// RoleBinding of the shipped role alone: Switch is cluster-scoped.
func TestDocumentedCommandAccess(t *testing.T) {
	e, backend, _ := claimSwitch(t, "access-leaf")
	ctx, name := t.Context(), e.sw.Name
	// What the manager creates for a port; an import completes it.
	port := &api.SwitchInterface{}
	if err := yaml.Unmarshal([]byte(`{"metadata":{"name":"access-leaf-ethernet0"},"spec":{"handle":"Ethernet0","nativeName":"Ethernet0","switchRef":{"name":"access-leaf"}}}`), port); err != nil {
		t.Fatal(err)
	}
	port.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(e.sw, api.GroupVersion.WithKind("Switch"))}
	create := func(objects ...client.Object) {
		t.Helper()
		for _, o := range objects {
			if err := e.admin.Create(ctx, o); err != nil {
				t.Fatal(err)
			}
		}
	}
	create(port)
	for _, role := range installedCommandRoles(t) {
		create(role)
	}
	user := func(name string) *rightsRecorder {
		t.Helper()
		u, err := e.env.AddUser(envtest.User{Name: name}, e.restConfig)
		if err != nil {
			t.Fatal(err)
		}
		return recordRights(t, u, e.admin.Scheme())
	}
	var stderr string
	run := func(c client.Client, args ...string) error {
		var out, errOut bytes.Buffer
		cmd := kubectlsonic.NewCommand(&kubectlsonic.Options{Client: c, Out: &out, PollInterval: 50 * time.Millisecond})
		cmd.SetErr(&errOut)
		cmd.SetArgs(args)
		err := cmd.ExecuteContext(ctx)
		stderr = errOut.String()
		return err
	}
	// The commands of the table, each with what the switch runs for it.
	commands := []struct {
		row   string
		args  []string
		sends api.SwitchCommandName
	}{
		{"status", []string{"status"}, ""},
		{"status SWITCH", []string{"status", name}, ""},
		{"result", []string{"result", name}, ""},
		{"cancel", []string{"cancel", name}, ""},
		{"show", []string{"show", name, "version"}, api.SwitchCommandShowVersion},
		{"run", []string{"run", name, "ShowVersion"}, api.SwitchCommandShowVersion},
		{"diff", []string{"diff", name}, api.SwitchCommandDiff},
		{"release", []string{"release", name, "VRF/x", "--yes"}, api.SwitchCommandReleaseClaims},
		{"reboot", []string{"reboot", name, "--yes"}, api.SwitchCommandReboot},
		{"claim", []string{"claim", name, "10", "--yes"}, api.SwitchCommandClaimVLANs},
		{"import", []string{"import", name}, api.SwitchCommandImport},
	}
	command := func() *api.SwitchCommand {
		t.Helper()
		c := &api.SwitchCommand{}
		if err := e.admin.Get(ctx, client.ObjectKey{Namespace: switchletTestNamespace, Name: name}, c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	refused := func(c client.Client, what string, text string, args ...string) {
		t.Helper()
		if err := run(c, args...); err == nil || !strings.Contains(err.Error(), "forbidden") || !strings.Contains(err.Error(), text) {
			t.Errorf("%s with %s: %v", args[0], what, err)
		}
	}
	// works runs a command twice, so that it creates the SwitchCommand and then
	// writes the existing one, and compares the rights it used with the table.
	rights := documentedRights(t)
	if got := slices.Sorted(maps.Keys(rights)); len(got) != len(commands) {
		t.Fatalf("the table has the commands %v", got)
	}
	works := func(c *rightsRecorder, n int) {
		t.Helper()
		cmd := commands[n]
		clear(c.used)
		if err := e.admin.Delete(ctx, &api.SwitchCommand{ObjectMeta: metav1.ObjectMeta{Namespace: switchletTestNamespace, Name: name}}); client.IgnoreNotFound(err) != nil {
			t.Fatal(err)
		}
		if cmd.sends == "" {
			if err := run(e.admin, "show", name, "version"); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			err := run(c, cmd.args...)
			if cmd.sends == "" && err != nil {
				t.Errorf("%s: %v", cmd.row, err)
			}
			if err != nil && strings.Contains(err.Error(), "forbidden") {
				t.Errorf("%s: %v", cmd.row, err)
			}
			// Whether the switch refuses it does not matter: it got there.
			if st := command().Status; cmd.sends != "" && (st.Command != cmd.sends || !api.SwitchCommandTerminal(st.Phase)) {
				t.Errorf("%s did not get to the switch: %v, %+v", cmd.row, err, st)
			}
		}
		if got := slices.Sorted(maps.Keys(c.used)); !slices.Equal(got, rights[cmd.row]) {
			t.Errorf("%s uses the rights\n%v, the docs list\n%v", cmd.row, got, rights[cmd.row])
		}
	}
	const claim, imports = 9, 10

	// The shipped role in a RoleBinding only.
	carol, access := user("carol"), documentedAccess(t, "command-access", "carol")
	create(access[0])
	eventually(t, "the RoleBinding", func() bool {
		return carol.List(ctx, &api.SwitchCommandList{}, client.InNamespace(switchletTestNamespace)) == nil
	})
	for _, cmd := range commands {
		refused(carol, "the RoleBinding only", `"switches"`, cmd.args...)
	}

	// The access for commands covers all of them but two.
	create(access[1:]...)
	eventually(t, "reading Switches", func() bool { return carol.List(ctx, &api.SwitchList{}) == nil })
	for n := range commands[:claim] {
		works(carol, n)
	}
	refused(carol, "the access for commands", `"switchvlans"`, commands[claim].args...)
	refused(carol, "the access for commands", "cannot list", commands[imports].args...)
	create(documentedAccess(t, "claim-access", "carol")...)
	eventually(t, "listing SwitchVLANs", func() bool { return carol.List(ctx, &api.SwitchVLANList{}) == nil })
	works(carol, claim)
	if len(backend.claims) != 1 {
		t.Errorf("claimed %v", backend.claims)
	}
	refused(carol, "the access for claims", "cannot list", commands[imports].args...)

	// An import needs its own access and the one for commands, not the one for
	// claims.
	dave := user("dave")
	create(documentedAccess(t, "command-access", "dave")[0], &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "dave-kubectl-sonic-read"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "kubectl-sonic-read"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "dave"}},
	})
	create(documentedAccess(t, "import-access", "dave")...)
	eventually(t, "listing SwitchVRFs", func() bool {
		return dave.List(ctx, &api.SwitchVRFList{}) == nil && dave.List(ctx, &api.SwitchList{}) == nil
	})
	works(dave, imports)
	if !strings.Contains(stderr, "2 objects printed") || !strings.Contains(stderr, "Not checked against the cluster") {
		t.Errorf("an import without the right to create: %s", stderr)
	}
	// With every right, it also asks in a dry run.
	erin := user("erin")
	create(&rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "erin"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "erin"}},
	})
	eventually(t, "erin's rights", func() bool { return erin.List(ctx, &api.SwitchList{}) == nil })
	clear(erin.used)
	if err := run(erin, commands[imports].args...); err != nil || strings.Contains(stderr, "Not checked") || !erin.used["create switchvrfs*"] || !erin.used["patch switchinterfaces*"] {
		t.Errorf("an import with every right: %v, used %v\n%s", err, erin.used, stderr)
	}

	// The viewer role instead of the editor role.
	frank, access := user("frank"), documentedAccess(t, "command-access", "frank")
	access[0].(*rbacv1.RoleBinding).RoleRef.Name = "sonic-operator-switchcommand-viewer-role"
	create(access[0], access[2])
	eventually(t, "frank's rights", func() bool {
		return frank.List(ctx, &api.SwitchList{}) == nil && frank.List(ctx, &api.SwitchCommandList{}, client.InNamespace(switchletTestNamespace)) == nil
	})
	for n := range commands[:3] {
		works(frank, n)
	}
	refused(frank, "the viewer role", `"switchcommands"`, commands[4].args...)

	// With the admission policies, a RoleBinding of the role each one names.
	installRebootPolicy(t, e)
	installCommandPolicy(t, e, "switchcommand-release")
	installCommandPolicy(t, e, "switchcommand-claim")
	for n, role := range map[int]string{7: "sonic-operator-switchcommand-release-role", 8: "sonic-operator-switchcommand-reboot-role", claim: "sonic-operator-switchcommand-claim-role"} {
		eventually(t, "the policy for "+role, func() bool {
			err := run(carol, commands[n].args...)
			return err != nil && strings.Contains(err.Error(), role)
		})
		create(&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "carol-" + role, Namespace: switchletTestNamespace},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "carol"}},
		})
		eventually(t, "the RoleBinding of "+role, func() bool {
			err := run(carol, commands[n].args...)
			return err == nil || !strings.Contains(err.Error(), role)
		})
		works(carol, n)
	}
}
