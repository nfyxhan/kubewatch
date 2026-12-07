package backup

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/nfyxhan/kubewatch/pkg/manager"
	"github.com/nfyxhan/kubewatch/pkg/utils"
)

const (
	backupAnnotation = "kubewatch.nfyxhan.github.io/backup"
	backupValue      = "true"
)

var errOwnerWaiting = errors.New("owner waiting")

type Options struct {
	Kubeconfig     string
	DestKubeconfig string
	GroupVersion   string
	Kinds          string
	ExcludeKinds   string
	Namespace      string
	Selector       string
	Names          string
	ExcludeNames   string
	GroupReplace   string
	DestQPS        float32
	DestBurst      int
	DryRun         bool
}

type resourceSpec struct {
	gvr        schema.GroupVersionResource
	dest       schema.GroupVersionResource
	kind       string
	keepStatus bool
}

type counts struct {
	create int64
	update int64
	skip   int64
	delete int64
	error  int64
}

type reporter struct {
	mu   sync.Mutex
	cur  map[string]counts
	last map[string]counts
	log  logr.Logger
}

type reconciler struct {
	client       client.Client
	dest         client.Client
	spec         resourceSpec
	oldGroup     string
	newGroup     string
	replace      bool
	dryRun       bool
	report       *reporter
	selector     labels.Selector
	names        []string
	excludeNames []string
}

func Run(ctx context.Context, opt Options) error {
	if opt.GroupVersion == "" {
		return fmt.Errorf("group-version is required")
	}
	if opt.DestKubeconfig == "" {
		return fmt.Errorf("dest-kubeconfig is required")
	}
	oldGroup, newGroup, replace, err := parseGroupReplace(opt.GroupReplace)
	if err != nil {
		return err
	}
	selector, err := labels.Parse(opt.Selector)
	if err != nil {
		return fmt.Errorf("selector: %w", err)
	}
	names := splitList(opt.Names)
	excludeNames := splitList(opt.ExcludeNames)
	srcCfg, err := loadConfig(opt.Kubeconfig)
	if err != nil {
		return err
	}
	destCfg, err := loadConfig(opt.DestKubeconfig)
	if err != nil {
		return err
	}
	srcCfg.QPS, srcCfg.Burst = 50, 100
	destCfg.QPS = opt.DestQPS
	destCfg.Burst = opt.DestBurst
	specs, err := selectResources(ctx, rest.CopyConfig(srcCfg), opt.GroupVersion, splitList(opt.Kinds), splitList(opt.ExcludeKinds), opt.Namespace, oldGroup, newGroup, replace)
	if err != nil {
		return err
	}
	srcMgr, err := ctrl.NewManager(srcCfg, ctrl.Options{
		Scheme:             runtime.NewScheme(),
		MetricsBindAddress: "0",
		Namespace:          opt.Namespace,
		NewClient:          cachingClient,
	})
	if err != nil {
		return err
	}
	destMgr, err := ctrl.NewManager(destCfg, ctrl.Options{
		Scheme:             runtime.NewScheme(),
		MetricsBindAddress: "0",
		Namespace:          opt.Namespace,
		NewClient:          cachingClient,
	})
	if err != nil {
		return err
	}
	if opt.DryRun {
		fmt.Println("dry-run")
	}
	rep := newReporter(ctrl.Log.WithName("backup"))
	go rep.run(ctx)
	for _, spec := range specs {
		spec := spec
		line := spec.gvr.Resource
		if spec.dest != spec.gvr {
			line = spec.gvr.Resource + " -> " + spec.dest.Group + "/" + spec.dest.Version
		}
		fmt.Printf("backup %s\n", line)
		srcObj := &unstructured.Unstructured{}
		srcObj.SetGroupVersionKind(schema.GroupVersionKind{Group: spec.gvr.Group, Version: spec.gvr.Version, Kind: spec.kind})
		destObj := &unstructured.Unstructured{}
		destObj.SetGroupVersionKind(schema.GroupVersionKind{Group: spec.dest.Group, Version: spec.dest.Version, Kind: spec.kind})
		if _, err := destMgr.GetCache().GetInformer(ctx, destObj); err != nil {
			return err
		}
		rec := &reconciler{
			client:       srcMgr.GetClient(),
			dest:         destMgr.GetClient(),
			spec:         spec,
			oldGroup:     oldGroup,
			newGroup:     newGroup,
			replace:      replace,
			dryRun:       opt.DryRun,
			report:       rep,
			selector:     selector,
			names:        names,
			excludeNames: excludeNames,
		}
		if err := ctrl.NewControllerManagedBy(srcMgr).
			Named(spec.gvr.Resource).
			For(srcObj, builder.WithPredicates(predicate.Funcs{
				CreateFunc: func(e event.CreateEvent) bool {
					return matchSource(selector, names, excludeNames, e.Object)
				},
				UpdateFunc: func(e event.UpdateEvent) bool {
					if !matchSource(selector, names, excludeNames, e.ObjectNew) {
						return false
					}
					oldObj, ok1 := e.ObjectOld.(*unstructured.Unstructured)
					newObj, ok2 := e.ObjectNew.(*unstructured.Unstructured)
					if !ok1 || !ok2 {
						return true
					}
					return !backupEqual(oldObj, newObj, spec.keepStatus, oldGroup, newGroup, replace)
				},
				DeleteFunc: func(e event.DeleteEvent) bool {
					return !nameExcluded(excludeNames, e.Object.GetName())
				},
			})).
			Complete(rec); err != nil {
			return err
		}
	}
	go func() {
		if err := destMgr.Start(ctx); err != nil {
			rep.log.Error(err, "dest manager")
		}
	}()
	if !destMgr.GetCache().WaitForCacheSync(ctx) {
		return fmt.Errorf("dest cache not sync")
	}
	return srcMgr.Start(ctx)
}

func (r *reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	src := &unstructured.Unstructured{}
	src.SetGroupVersionKind(schema.GroupVersionKind{Group: r.spec.gvr.Group, Version: r.spec.gvr.Version, Kind: r.spec.kind})
	err := r.client.Get(ctx, req.NamespacedName, src)
	if apierrors.IsNotFound(err) {
		if nameExcluded(r.excludeNames, req.Name) {
			return reconcile.Result{}, nil
		}
		err = r.remove(ctx, req.NamespacedName)
	} else if err == nil {
		if !matchSource(r.selector, r.names, r.excludeNames, src) {
			return reconcile.Result{}, nil
		}
		err = r.upsert(ctx, src)
	}
	if errors.Is(err, errOwnerWaiting) {
		return reconcile.Result{Requeue: true}, nil
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return reconcile.Result{}, nil
		}
		r.report.fail(r.spec.gvr.Resource, requestKey(req.NamespacedName), err)
		return reconcile.Result{}, err
	}
	return reconcile.Result{}, nil
}

func matchSource(selector labels.Selector, names, excludeNames []string, obj metav1.Object) bool {
	if nameExcluded(excludeNames, obj.GetName()) {
		return false
	}
	if selector != nil && !selector.Empty() && !selector.Matches(labels.Set(obj.GetLabels())) {
		return false
	}
	if len(names) == 0 {
		return true
	}
	name := obj.GetName()
	for _, part := range names {
		if strings.Contains(name, part) {
			return true
		}
	}
	return false
}

func nameExcluded(excludeNames []string, name string) bool {
	for _, part := range excludeNames {
		if name == part {
			return true
		}
	}
	return false
}

func cachingClient(cache cache.Cache, config *rest.Config, options client.Options, uncached ...client.Object) (client.Client, error) {
	c, err := client.New(config, options)
	if err != nil {
		return nil, err
	}
	return client.NewDelegatingClient(client.NewDelegatingClientInput{
		CacheReader:       cache,
		Client:            c,
		UncachedObjects:   uncached,
		CacheUnstructured: true,
	})
}

func newReporter(log logr.Logger) *reporter {
	return &reporter{
		cur:  map[string]counts{},
		last: map[string]counts{},
		log:  log,
	}
}

func (r *reporter) run(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			r.flush()
			return
		case <-t.C:
			r.flush()
		}
	}
}

func (r *reporter) flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := make([]string, 0, len(r.cur))
	for name := range r.cur {
		names = append(names, name)
	}
	sort.Strings(names)
	now := time.Now().Local().Format("2006-01-02 15:04:05.999")
	for _, name := range names {
		cur := r.cur[name]
		if cur == r.last[name] {
			continue
		}
		fmt.Printf("%s %s create=%d update=%d skip=%d delete=%d error=%d\n",
			now, name, cur.create, cur.update, cur.skip, cur.delete, cur.error)
		r.last[name] = cur
	}
}

func (r *reporter) action(resource, action, object string) {
	r.mu.Lock()
	c := r.cur[resource]
	switch action {
	case "create":
		c.create++
	case "update":
		c.update++
	case "skip":
		c.skip++
	case "delete":
		c.delete++
	}
	r.cur[resource] = c
	r.mu.Unlock()
	r.log.Info(action, "resource", resource, "object", object)
}

func (r *reporter) fail(resource, object string, err error) {
	r.mu.Lock()
	c := r.cur[resource]
	c.error++
	r.cur[resource] = c
	r.mu.Unlock()
	r.log.Error(err, "backup", "resource", resource, "object", object)
}

func (r *reconciler) destObject() *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: r.spec.dest.Group, Version: r.spec.dest.Version, Kind: r.spec.kind})
	return obj
}

func (r *reconciler) upsert(ctx context.Context, src *unstructured.Unstructured) error {
	obj := prepare(src, r.spec.keepStatus, r.oldGroup, r.newGroup, r.replace)
	key := client.ObjectKey{Namespace: obj.GetNamespace(), Name: obj.GetName()}
	existing := r.destObject()
	err := r.dest.Get(ctx, key, existing)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	notFound := apierrors.IsNotFound(err)
	if !notFound && !marked(existing) {
		r.report.action(r.spec.gvr.Resource, "skip", itemKey(obj))
		return nil
	}
	missing, err := r.remapOwners(ctx, obj)
	if err != nil {
		return err
	}
	if missing != "" {
		r.report.log.Info("wait", "resource", r.spec.gvr.Resource, "object", itemKey(obj), "owner", missing)
		return errOwnerWaiting
	}
	if notFound {
		if r.dryRun {
			r.report.action(r.spec.gvr.Resource, "create", itemKey(obj))
			return nil
		}
		err = r.dest.Create(ctx, obj)
		if apierrors.IsAlreadyExists(err) {
			existing = r.destObject()
			err = r.dest.Get(ctx, key, existing)
			if err != nil {
				return err
			}
			if !marked(existing) {
				r.report.action(r.spec.gvr.Resource, "skip", itemKey(obj))
				return nil
			}
		} else {
			if err == nil {
				r.report.action(r.spec.gvr.Resource, "create", itemKey(obj))
			}
			return err
		}
	}
	if !marked(existing) {
		r.report.action(r.spec.gvr.Resource, "skip", itemKey(obj))
		return nil
	}
	if samePayload(obj, existing, r.spec.keepStatus) {
		return nil
	}
	if r.dryRun {
		r.report.action(r.spec.gvr.Resource, "update", itemKey(obj))
		return nil
	}
	obj.SetResourceVersion(existing.GetResourceVersion())
	err = r.dest.Update(ctx, obj)
	if apierrors.IsConflict(err) {
		existing = r.destObject()
		err = r.dest.Get(ctx, key, existing)
		if err != nil {
			return err
		}
		if !marked(existing) {
			r.report.action(r.spec.gvr.Resource, "skip", itemKey(obj))
			return nil
		}
		if samePayload(obj, existing, r.spec.keepStatus) {
			return nil
		}
		obj.SetResourceVersion(existing.GetResourceVersion())
		err = r.dest.Update(ctx, obj)
	}
	if err == nil {
		r.report.action(r.spec.gvr.Resource, "update", itemKey(obj))
	}
	return err
}

func (r *reconciler) remapOwners(ctx context.Context, obj *unstructured.Unstructured) (string, error) {
	refs := obj.GetOwnerReferences()
	if len(refs) == 0 {
		return "", nil
	}
	out := make([]metav1.OwnerReference, len(refs))
	var missing []string
	for i, ref := range refs {
		gv, err := schema.ParseGroupVersion(ref.APIVersion)
		if err != nil {
			return "", fmt.Errorf("owner %s: %w", ref.Name, err)
		}
		if r.replace && gv.Group == r.oldGroup {
			gv.Group = r.newGroup
		}
		owner := &unstructured.Unstructured{}
		owner.SetGroupVersionKind(gv.WithKind(ref.Kind))
		err = r.dest.Get(ctx, client.ObjectKey{Namespace: obj.GetNamespace(), Name: ref.Name}, owner)
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			missing = append(missing, gv.String()+" "+ref.Kind+"/"+ref.Name)
			continue
		}
		if err != nil {
			return "", err
		}
		ref.APIVersion = gv.String()
		ref.UID = owner.GetUID()
		out[i] = ref
	}
	if len(missing) > 0 {
		return strings.Join(missing, ","), nil
	}
	obj.SetOwnerReferences(out)
	return "", nil
}

func (r *reconciler) remove(ctx context.Context, key types.NamespacedName) error {
	existing := r.destObject()
	err := r.dest.Get(ctx, key, existing)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !marked(existing) {
		r.report.action(r.spec.gvr.Resource, "skip", requestKey(key))
		return nil
	}
	if r.dryRun {
		r.report.action(r.spec.gvr.Resource, "delete", requestKey(key))
		return nil
	}
	err = r.dest.Delete(ctx, existing)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err == nil {
		r.report.action(r.spec.gvr.Resource, "delete", requestKey(key))
	}
	return err
}

func prepare(src *unstructured.Unstructured, keepStatus bool, oldGroup, newGroup string, replace bool) *unstructured.Unstructured {
	obj := src.DeepCopy()
	obj.SetResourceVersion("")
	obj.SetUID("")
	obj.SetManagedFields(nil)
	if !keepStatus {
		unstructured.RemoveNestedField(obj.Object, "status")
	}
	if replace {
		gv, err := schema.ParseGroupVersion(obj.GetAPIVersion())
		if err == nil && gv.Group == oldGroup {
			gv.Group = newGroup
			obj.SetAPIVersion(gv.String())
		}
	}
	ann := obj.GetAnnotations()
	if ann == nil {
		ann = map[string]string{}
	} else {
		ann = copyMap(ann)
	}
	ann[backupAnnotation] = backupValue
	obj.SetAnnotations(ann)
	return obj
}

func marked(obj metav1.Object) bool {
	return obj.GetAnnotations()[backupAnnotation] == backupValue
}

func copyMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func itemKey(obj *unstructured.Unstructured) string {
	if ns := obj.GetNamespace(); ns != "" {
		return ns + "/" + obj.GetName()
	}
	return obj.GetName()
}

func requestKey(key types.NamespacedName) string {
	if key.Namespace != "" {
		return key.Namespace + "/" + key.Name
	}
	return key.Name
}

func backupEqual(oldObj, newObj *unstructured.Unstructured, keepStatus bool, oldGroup, newGroup string, replace bool) bool {
	left := view(prepare(oldObj, keepStatus, oldGroup, newGroup, replace), true)
	right := view(prepare(newObj, keepStatus, oldGroup, newGroup, replace), true)
	return equality.Semantic.DeepEqual(left.Object, right.Object)
}

func samePayload(desired, current *unstructured.Unstructured, keepStatus bool) bool {
	return equality.Semantic.DeepEqual(view(desired, keepStatus).Object, view(current, keepStatus).Object)
}

func view(obj *unstructured.Unstructured, keepStatus bool) *unstructured.Unstructured {
	out := obj.DeepCopy()
	out.SetResourceVersion("")
	out.SetUID("")
	out.SetManagedFields(nil)
	out.SetGeneration(0)
	out.SetCreationTimestamp(metav1.Time{})
	out.SetSelfLink("")
	if !keepStatus {
		unstructured.RemoveNestedField(out.Object, "status")
	}
	return out
}

func selectResources(ctx context.Context, cfg *rest.Config, groupVersion string, kinds, exclude []string, namespace, oldGroup, newGroup string, replace bool) ([]resourceSpec, error) {
	list, err := manager.NewSchemeClient(cfg).ListApiResources(ctx, groupVersion)
	if err != nil {
		return nil, err
	}
	gvText := list.GroupVersion
	if gvText == "" {
		gvText = groupVersion
	}
	gv, err := schema.ParseGroupVersion(gvText)
	if err != nil {
		return nil, err
	}
	statusResource := map[string]bool{}
	for _, item := range list.APIResources {
		parent := strings.TrimSuffix(item.Name, "/status")
		if parent != item.Name && !strings.Contains(parent, "/") {
			statusResource[parent] = true
		}
	}
	explicit := len(kinds) > 0
	matched := map[string]bool{}
	seen := map[string]bool{}
	out := make([]resourceSpec, 0)
	for _, item := range list.APIResources {
		if strings.Contains(item.Name, "/") || seen[item.Name] {
			continue
		}
		if explicit {
			hit := false
			for _, kind := range kinds {
				if resourceMatches(item, kind) {
					hit = true
					matched[kind] = true
				}
			}
			if !hit {
				continue
			}
		} else if !hasVerb(item, "list") || !hasVerb(item, "watch") {
			continue
		}
		if namespace != "" && !item.Namespaced {
			if explicit {
				return nil, fmt.Errorf("%s is cluster-scoped", item.Kind)
			}
			continue
		}
		if excluded(item, exclude) {
			continue
		}
		seen[item.Name] = true
		group, version := gv.Group, gv.Version
		if item.Group != "" {
			group = item.Group
		}
		if item.Version != "" {
			version = item.Version
		}
		gvr := schema.GroupVersionResource{Group: group, Version: version, Resource: item.Name}
		dest := gvr
		if replace && group == oldGroup {
			dest.Group = newGroup
		}
		out = append(out, resourceSpec{
			gvr:        gvr,
			dest:       dest,
			kind:       item.Kind,
			keepStatus: !statusResource[item.Name],
		})
	}
	if explicit {
		missing := make([]string, 0)
		for _, kind := range kinds {
			if !matched[kind] {
				missing = append(missing, kind)
			}
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("kind not found: %s", strings.Join(missing, ","))
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no resources to backup")
	}
	return out, nil
}

func excluded(item metav1.APIResource, exclude []string) bool {
	for _, token := range exclude {
		if resourceMatches(item, token) {
			return true
		}
	}
	return false
}

func resourceMatches(item metav1.APIResource, token string) bool {
	if strings.EqualFold(item.Kind, token) || strings.EqualFold(item.Name, token) || strings.EqualFold(item.SingularName, token) {
		return true
	}
	for _, short := range item.ShortNames {
		if strings.EqualFold(short, token) {
			return true
		}
	}
	return false
}

func hasVerb(item metav1.APIResource, verb string) bool {
	for _, v := range item.Verbs {
		if v == verb {
			return true
		}
	}
	return false
}

func splitList(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func parseGroupReplace(s string) (string, string, bool, error) {
	if s == "" {
		return "", "", false, nil
	}
	i := strings.Index(s, "=")
	if i < 0 {
		return "", "", false, fmt.Errorf("group-replace must be old=new")
	}
	return s[:i], s[i+1:], true, nil
}

func loadConfig(path string) (*rest.Config, error) {
	path = utils.ExpandHome(path)
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if path != "" {
		rules.ExplicitPath = path
	}
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
}
