// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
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

// documentedYAML returns the YAML block that follows marker in
// docs/usage/switchcommand.md, for user instead of alice.
func documentedYAML(t *testing.T, marker, user string) string {
	t.Helper()
	_, block, ok := strings.Cut(commandDocs(t), "<!-- "+marker+" -->\n```yaml\n")
	block, _, end := strings.Cut(block, "```")
	if !ok || !end {
		t.Fatalf("the docs have no YAML block %s", marker)
	}
	return strings.ReplaceAll(block, "alice", user)
}

// documentedAccess returns the bindings of documentedYAML. The roles are the
// shipped ones, so the docs hold none.
func documentedAccess(t *testing.T, marker, user string) []client.Object {
	t.Helper()
	var out []client.Object
	for _, part := range strings.Split(documentedYAML(t, marker, user), "---\n") {
		var kind metav1.TypeMeta
		if err := yaml.Unmarshal([]byte(part), &kind); err != nil {
			t.Fatal(err)
		}
		o := map[string]client.Object{"RoleBinding": &rbacv1.RoleBinding{}, "ClusterRoleBinding": &rbacv1.ClusterRoleBinding{}}[kind.Kind]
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

// crdPlurals returns the resource name of every kind.
func crdPlurals(t *testing.T) map[string]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "..", "..", "config", "crd", "bases", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		crd := &apiextensionsv1.CustomResourceDefinition{}
		if err := yaml.Unmarshal(data, crd); err != nil {
			t.Fatal(err)
		}
		out[crd.Spec.Names.Kind] = crd.Spec.Names.Plural
	}
	return out
}

// documentedRights returns the table of docs/usage/switchcommand.md: for each
// command its rights as rightsRecorder writes them. A verb without a resource is
// for every kind that the docs say an import prints.
func documentedRights(t *testing.T) map[string][]string {
	t.Helper()
	_, table, ok := strings.Cut(commandDocs(t), "<!-- command-rights -->\n")
	table, _, end := strings.Cut(table, "\n\n")
	if !ok || !end {
		t.Fatal("the docs have no table of rights")
	}
	code := regexp.MustCompile("`([^`]*)`")
	words := func(s string) []string {
		var out []string
		for _, m := range code.FindAllStringSubmatch(s, -1) {
			out = append(out, m[1])
		}
		return out
	}
	_, kinds, ok := strings.Cut(commandDocs(t), " Kinds: ")
	kinds, _, end = strings.Cut(kinds, "`. ")
	if !ok || !end {
		t.Fatal("the docs do not list the kinds of an import")
	}
	plurals := crdPlurals(t)
	var imported []string
	for _, kind := range words(kinds + "`") {
		plural := plurals[kind]
		if plural == "" {
			t.Fatalf("the docs name the kind %s, which has no CRD", kind)
		}
		imported = append(imported, plural)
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

// commandRole matches the names of the shipped roles for commands, with or
// without a prefix.
var commandRole = regexp.MustCompile(`(^|-)(switchcommand|kubectl-sonic)-[a-z-]+-role$`)

// installedRBAC is what a kustomization creates.
type installedRBAC struct {
	// roles are the ClusterRoles for commands.
	roles map[string]*rbacv1.ClusterRole
	// bindings are the roles of all bindings.
	bindings map[string]rbacv1.RoleRef
	// aggregating are all ClusterRoles that take in the rules of others.
	aggregating []string
}

// installation renders the kustomization in dir. Envtest brings kubectl.
func installation(t *testing.T, dir string) installedRBAC {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), filepath.Join(envtestAssets(), "kubectl"), "kustomize", dir)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("kubectl kustomize %s: %v\n%s", dir, err, stderr.String())
	}
	r := installedRBAC{roles: map[string]*rbacv1.ClusterRole{}, bindings: map[string]rbacv1.RoleRef{}}
	for _, part := range strings.Split(string(out), "\n---\n") {
		var kind metav1.TypeMeta
		if err := yaml.Unmarshal([]byte(part), &kind); err != nil {
			t.Fatal(err)
		}
		switch kind.Kind {
		case "ClusterRole":
			role := &rbacv1.ClusterRole{}
			if err := yaml.UnmarshalStrict([]byte(part), role); err != nil {
				t.Fatal(err)
			}
			if commandRole.MatchString(role.Name) {
				r.roles[role.Name] = role
			}
			if role.AggregationRule != nil {
				r.aggregating = append(r.aggregating, role.Name)
			}
		case "RoleBinding", "ClusterRoleBinding":
			// Both have the same fields.
			b := &rbacv1.RoleBinding{}
			if err := yaml.UnmarshalStrict([]byte(part), b); err != nil {
				t.Fatal(err)
			}
			r.bindings[kind.Kind+" "+b.Name] = b.RoleRef
		}
	}
	return r
}

var configDir = filepath.Join("..", "..", "..", "config")

func installedCommandRoles(t *testing.T) map[string]*rbacv1.ClusterRole {
	t.Helper()
	return installation(t, filepath.Join(configDir, "default")).roles
}

// Every installation has all roles for commands. Nothing that config/ can
// create gives one of them to anybody: not with a binding, and not through a
// role that takes in the rules of others. That holds for every kustomization,
// and for each component on top of the install profile.
func TestInstallationBindsNoCommandRole(t *testing.T) {
	if envtestAssets() == "" {
		t.Skip("envtest binaries not found; run make setup-envtest or make test")
	}
	want := installedCommandRoles(t)
	profile := filepath.Join(configDir, "install", "switchlet")
	dirs, components := map[string]string{}, 0
	err := filepath.WalkDir(configDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.Name() != "kustomization.yaml" {
			return err
		}
		dir := filepath.Dir(path)
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !strings.Contains(string(data), "\nkind: Component\n") {
			dirs[dir] = dir
			return nil
		}
		if filepath.Dir(dir) != filepath.Join(configDir, "install", "components") {
			return nil // a part of the profile
		}
		components++
		included, err := os.ReadFile(filepath.Join(profile, "kustomization.yaml"))
		if err != nil || strings.Contains(string(included), "\n- ../components/"+filepath.Base(dir)+"\n") {
			return err
		}
		tmp, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			return err
		}
		rel := func(dir string) string {
			abs, absErr := filepath.Abs(dir)
			out, relErr := filepath.Rel(tmp, abs)
			if err := errors.Join(absErr, relErr); err != nil {
				t.Fatal(err)
			}
			return out
		}
		dirs[dir] = tmp
		return os.WriteFile(filepath.Join(tmp, "kustomization.yaml"), fmt.Appendf(nil, "resources: [%s]\ncomponents: [%s]\n", rel(profile), rel(dir)), 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	if components < 4 || dirs[profile] == "" || dirs[filepath.Join(configDir, "default")] == "" {
		t.Fatalf("%d components, kustomizations %v", components, slices.Sorted(maps.Keys(dirs)))
	}
	for name, dir := range dirs {
		got := installation(t, dir)
		if name == filepath.Join(configDir, "default") || strings.HasPrefix(name, filepath.Join(configDir, "install")) {
			if len(got.roles) != 8 || !reflect.DeepEqual(got.roles, want) {
				t.Errorf("%s has the roles %v", name, slices.Sorted(maps.Keys(got.roles)))
			}
			if len(got.bindings) == 0 {
				t.Errorf("%s: no binding found, not even the manager's", name)
			}
		}
		for binding, ref := range got.bindings {
			if commandRole.MatchString(ref.Name) {
				t.Errorf("%s: %s grants %s", name, binding, ref.Name)
			}
		}
		for _, role := range got.aggregating {
			t.Errorf("%s: %s takes in the rules of other roles", name, role)
		}
		for _, role := range got.roles {
			for label := range role.Labels {
				if strings.HasPrefix(label, "rbac.authorization.k8s.io/") {
					t.Errorf("%s: %s has the label %s", name, role.Name, label)
				}
			}
		}
	}
}

// The docs name the roles for commands as the documented installation creates
// them, except where they speak of an earlier release. The admission policies
// name them so too.
func TestDocumentedRoleNames(t *testing.T) {
	if envtestAssets() == "" {
		t.Skip("envtest binaries not found; run make setup-envtest or make test")
	}
	roles := installedCommandRoles(t)
	docs, upgrading, ok := strings.Cut(commandDocs(t), "\n## Upgrading\n")
	if !ok || len(roles) != 8 {
		t.Fatalf("roles %v", slices.Collect(maps.Keys(roles)))
	}
	named := map[string]bool{}
	for _, name := range append(regexp.MustCompile("[a-z-]*(switchcommand|kubectl-sonic)-[a-z-]+-role").FindAllString(docs, -1),
		regexp.MustCompile("sonic-operator-(switchcommand|kubectl-sonic)-[a-z-]+-role").FindAllString(upgrading, -1)...) {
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

// The shipped roles that the docs bind for reading grant what the table lists
// for the whole cluster, and nothing else.
func TestReadRolesMatchTheTable(t *testing.T) {
	if envtestAssets() == "" {
		t.Skip("envtest binaries not found; run make setup-envtest or make test")
	}
	roles := installedCommandRoles(t)
	granted := func(marker string) []string {
		t.Helper()
		var out []string
		for _, o := range documentedAccess(t, marker, "alice") {
			b, ok := o.(*rbacv1.ClusterRoleBinding)
			if !ok {
				continue
			}
			role := roles[b.RoleRef.Name]
			if role == nil {
				t.Fatalf("%s: config/default does not create %s", marker, b.RoleRef.Name)
			}
			for _, r := range role.Rules {
				if !slices.Equal(r.APIGroups, []string{api.GroupVersion.Group}) || len(r.ResourceNames)+len(r.NonResourceURLs) > 0 {
					t.Errorf("%s: unexpected rule %+v", role.Name, r)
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
	base := granted("read-access")
	want := map[string]map[string]bool{"read-access": {}, "claim-access": {}, "import-access": {}}
	for command, rights := range documentedRights(t) {
		marker := "read-access"
		if command == "claim" || command == "import" {
			marker = command + "-access"
		}
		for _, r := range rights {
			// The other two come in addition to the access for commands.
			if strings.HasSuffix(r, "*") && (marker == "read-access" || !slices.Contains(base, r)) {
				want[marker][r] = true
			}
		}
	}
	for marker, rights := range want {
		if got, listed := granted(marker), slices.Sorted(maps.Keys(rights)); !slices.Equal(got, listed) {
			t.Errorf("the role of %s grants\n%v, the table lists\n%v", marker, got, listed)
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
	carol := user("carol")
	create(documentedAccess(t, "command-access", "carol")...)
	eventually(t, "the RoleBinding", func() bool {
		return carol.List(ctx, &api.SwitchCommandList{}, client.InNamespace(switchletTestNamespace)) == nil
	})
	for _, cmd := range commands {
		refused(carol, "the RoleBinding only", `"switches"`, cmd.args...)
	}

	// The access for commands covers all of them but two.
	create(documentedAccess(t, "read-access", "carol")...)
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
	create(documentedAccess(t, "command-access", "dave")...)
	create(documentedAccess(t, "read-access", "dave")...)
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
	frank, view := user("frank"), documentedAccess(t, "command-access", "frank")
	view[0].SetName("frank-switchcommand-viewer")
	view[0].(*rbacv1.RoleBinding).RoleRef.Name = "sonic-operator-switchcommand-viewer-role"
	create(view...)
	create(documentedAccess(t, "read-access", "frank")...)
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

// The access that earlier docs had users create by hand, for alice. The first
// is the YAML for claims of v0.2.0-beta.3.
const (
	exampleRoleBinding = `apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: BINDING, namespace: sonic-switches}
subjects: [{apiGroup: rbac.authorization.k8s.io, kind: User, name: alice}]
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: ROLE}
---
`
	exampleRole = `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: NAME}
rules: [RULES]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: alice-NAME}
subjects: [{apiGroup: rbac.authorization.k8s.io, kind: User, name: alice}, {apiGroup: rbac.authorization.k8s.io, kind: User, name: witness}]
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: NAME}
---
`
)

// The steps under "Upgrading" lead from the roles that earlier docs had users
// create by hand to the shipped ones: every command block of the docs runs as
// printed, access that worked keeps working after each step, whoever could only
// view never gets to run a command, and nothing of the old roles is left. The
// cluster also has the roles for reading without a prefix, to show that no step
// takes them for the old ones.
func TestUpgradeToShippedReadRoles(t *testing.T) {
	e, _, _ := claimSwitch(t, "upgrade-leaf")
	ctx, name := t.Context(), e.sw.Name
	create := func(o client.Object) {
		t.Helper()
		if err := e.admin.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	for _, role := range installedCommandRoles(t) {
		create(role)
	}
	for _, role := range installation(t, filepath.Join(configDir, "rbac")).roles {
		if strings.HasPrefix(role.Name, "kubectl-sonic-") {
			create(role)
			create(&rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "other-" + role.Name},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
				Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "other"}},
			})
		}
	}
	root, err := e.env.AddUser(envtest.User{Name: "root", Groups: []string{"system:masters"}}, e.restConfig)
	if err != nil {
		t.Fatal(err)
	}
	kubeconfig, err := root.KubeConfig()
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(file, kubeconfig, 0o600); err != nil {
		t.Fatal(err)
	}
	assets, err := filepath.Abs(envtestAssets())
	if err != nil {
		t.Fatal(err)
	}
	shell := func(script, stdin string) (string, error) {
		cmd := exec.CommandContext(ctx, "sh", "-c", script)
		cmd.Env = append(os.Environ(), "KUBECONFIG="+file, "PATH="+assets+string(os.PathListSeparator)+os.Getenv("PATH"))
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	must := func(t *testing.T, script, stdin string) string {
		t.Helper()
		out, err := shell(script, stdin)
		if err != nil {
			t.Fatalf("%s: %v\n%s", script, err, out)
		}
		return out
	}
	_, entry, ok := strings.Cut(commandDocs(t), "- **The roles for reading come with the installation.**")
	entry, _, end := strings.Cut(entry, "\n- **")
	var steps []string
	for _, m := range regexp.MustCompile("(?s)```sh\n(.*?)```").FindAllStringSubmatch(entry, -1) {
		steps = append(steps, strings.TrimSpace(m[1]))
	}
	if !ok || !end || len(steps) != 7 {
		t.Fatalf("the docs have the steps %q", steps)
	}
	userOf := func(t *testing.T, user string) client.Client {
		t.Helper()
		u, err := e.env.AddUser(envtest.User{Name: user}, e.restConfig)
		if err != nil {
			t.Fatal(err)
		}
		return recordRights(t, u, e.admin.Scheme())
	}
	roleBinding := func(name, role string) string {
		return strings.NewReplacer("BINDING", name, "ROLE", role).Replace(exampleRoleBinding)
	}
	example := func(name, rules string) string {
		return strings.NewReplacer("NAME", name, "RULES", rules).Replace(exampleRole)
	}
	var imported []string
	for _, r := range documentedRights(t)["import"] {
		if resource, ok := strings.CutPrefix(r, "list "); ok {
			imported = append(imported, strings.TrimSuffix(resource, "*"))
		}
	}
	const editor, viewer = "switchcommand-editor-role", "switchcommand-viewer-role"
	const binding, prefix = "alice-switchcommand-editor", "sonic-operator-"
	betaRead := example("kubectl-sonic-claim-read",
		"{apiGroups: [sonic.k8c.io], resources: [switches], verbs: [get]}, {apiGroups: [sonic.k8c.io], resources: [switchvlans], verbs: [list]}")
	read := example("kubectl-sonic-read", "{apiGroups: [sonic.k8c.io], resources: [switches], verbs: [get, list]}")
	later := roleBinding(binding, prefix+editor) + read +
		example("kubectl-sonic-claim-read", "{apiGroups: [sonic.k8c.io], resources: [switchvlans], verbs: [list]}") +
		example("kubectl-sonic-import-read", "{apiGroups: [sonic.k8c.io], resources: ["+strings.Join(imported, ", ")+"], verbs: [list]}")

	for _, tc := range []struct {
		user, objects string
		// binding is the name of the RoleBinding.
		binding string
		// worked says that the user had access, wrongRole that the RoleBinding
		// names a role that does not exist, noRead that the user had no role for
		// reading, viewer that the user may not run commands.
		worked, wrongRole, noRead, imports, viewer bool
	}{
		{user: "beta", objects: roleBinding(binding, editor) + betaRead, binding: binding, wrongRole: true},
		{user: "corrected", objects: roleBinding(binding, prefix+editor) + betaRead, binding: binding, worked: true},
		{user: "later", objects: later, binding: binding, worked: true, imports: true},
		{user: "vera", objects: roleBinding("view-alice", viewer), binding: "view-alice", wrongRole: true, noRead: true, viewer: true},
		{user: "victor", objects: roleBinding(binding, prefix+viewer) + read, binding: binding, worked: true, viewer: true},
		{user: "viola", objects: roleBinding("view-alice", prefix+viewer) + read, binding: "view-alice", worked: true, viewer: true},
	} {
		t.Run(tc.user, func(t *testing.T) {
			as := func(s string) string { return strings.ReplaceAll(s, "alice", tc.user) }
			c, witness := userOf(t, tc.user), userOf(t, "witness")
			// allowed runs what the user may do. It also checks that a viewer may
			// not write a SwitchCommand, which is what runs a command.
			allowed := func() error {
				argv := [][]string{{"show", name, "version"}, {"claim", name, "10", "--yes"}}
				if tc.imports {
					argv = append(argv, []string{"import", name})
				}
				if tc.viewer {
					argv = [][]string{{"status"}, {"status", name}}
					for _, verb := range []string{"create", "update", "patch", "delete"} {
						review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{User: tc.user, ResourceAttributes: &authorizationv1.ResourceAttributes{
							Namespace: switchletTestNamespace, Verb: verb, Group: api.GroupVersion.Group, Resource: "switchcommands", Name: name}}}
						if err := e.admin.Create(ctx, review); err != nil {
							t.Fatal(err)
						}
						if review.Status.Allowed {
							t.Errorf("the viewer may %s a SwitchCommand: %s", verb, review.Status.Reason)
						}
					}
				}
				for _, args := range argv {
					var out bytes.Buffer
					cmd := kubectlsonic.NewCommand(&kubectlsonic.Options{Client: c, Out: &out, PollInterval: 50 * time.Millisecond})
					cmd.SetErr(&out)
					cmd.SetArgs(args)
					if err := cmd.ExecuteContext(ctx); err != nil {
						return fmt.Errorf("%s: %w", args[0], err)
					}
				}
				return nil
			}
			must(t, "kubectl apply -f -", as(tc.objects))
			// The witness is only in the old bindings for reading.
			reads := func() bool { return witness.Get(ctx, client.ObjectKey{Name: name}, &api.Switch{}) == nil }
			eventually(t, "the old access", func() bool {
				err := allowed()
				if (err == nil) != tc.worked {
					t.Logf("the old access: %v", err)
				}
				return reads() != tc.noRead && (err == nil) == tc.worked
			})

			// Each role twice: with the prefix and without it.
			if out := must(t, as(steps[0]), ""); strings.Count(out, "-read-role") != 6 || strings.Count(out, "\n") != 6 {
				t.Errorf("the roles for reading: %s", out)
			}
			if out := must(t, as(steps[1]), ""); !strings.HasPrefix(out, as(tc.binding)+" ") || strings.Count(out, "\n") != 1 {
				t.Errorf("the RoleBinding of the user: %s", out)
			}
			// The reason for the new names and for the deletion.
			if strings.Contains(tc.objects, "name: kubectl-sonic-read}") {
				renamed := strings.ReplaceAll(documentedYAML(t, "read-access", tc.user), tc.user+"-sonic-read", tc.user+"-kubectl-sonic-read")
				if out, err := shell("kubectl apply -f -", renamed); err == nil || !strings.Contains(out, "roleRef") {
					t.Errorf("the role of a binding was changed: %v\n%s", err, out)
				}
			}
			access := documentedYAML(t, "read-access", tc.user)
			if !tc.viewer {
				access += "---\n" + documentedYAML(t, "claim-access", tc.user)
			}
			if tc.imports {
				access += "---\n" + documentedYAML(t, "import-access", tc.user)
			}
			if tc.wrongRole {
				again := documentedYAML(t, "command-access", tc.user)
				if tc.viewer {
					if strings.Count(again, "editor") != 2 {
						t.Fatalf("not two names with editor: %s", again)
					}
					again = strings.ReplaceAll(again, "editor", "viewer")
				}
				must(t, strings.ReplaceAll(steps[2], binding, as(tc.binding)), "")
				access += "---\n" + again
			}
			must(t, "kubectl apply -f -", access)
			if err := allowed(); tc.worked && err != nil {
				t.Errorf("after the new access was applied: %v", err)
			}
			out := must(t, as(steps[3]), "")
			if strings.Count(out, "ClusterRole/sonic-operator-kubectl-sonic-") != strings.Count(access, "kind: ClusterRoleBinding") {
				t.Errorf("the new bindings: %s", out)
			}
			if got := [2]int{strings.Count(out, "ClusterRole/"+prefix+editor), strings.Count(out, "ClusterRole/"+prefix+viewer)}; (tc.viewer && got != [2]int{0, 1}) || (!tc.viewer && got != [2]int{1, 0}) {
				t.Errorf("editor and viewer roles %v: %s", got, out)
			}
			must(t, as(steps[4]), "")
			// kube-apiserver sees the deletions in order: import comes last.
			eventually(t, "the end of the old access", func() bool {
				return apierrors.IsForbidden(witness.Get(ctx, client.ObjectKey{Name: name}, &api.Switch{})) &&
					apierrors.IsForbidden(witness.List(ctx, &api.SwitchVLANList{})) && apierrors.IsForbidden(witness.List(ctx, &api.SwitchVRFList{}))
			})
			if err := allowed(); err != nil {
				t.Errorf("with the shipped roles only: %v", err)
			}
			if out, err := shell(as(steps[5]), ""); err == nil || out != "" {
				t.Errorf("bindings of the old roles: %v\n%s", err, out)
			}
			must(t, as(steps[6]), "")
			out = must(t, "kubectl get clusterroles,clusterrolebindings -o name", "")
			if regexp.MustCompile(`(?m)[/-]kubectl-sonic-(claim-|import-)?read$`).MatchString(out) {
				t.Errorf("left over: %s", out)
			}
			if strings.Count(out, "clusterrole.rbac.authorization.k8s.io/kubectl-sonic-") != 3 || strings.Count(out, "/sonic-operator-kubectl-sonic-") != 3 {
				t.Errorf("a shipped role was deleted: %s", out)
			}
		})
	}
}
