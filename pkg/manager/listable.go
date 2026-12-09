package manager

import (
	"context"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type ListableObject struct {
	SchemeObject
	Kind       string
	Resource   string
	Namespaced bool
}

type SelectListableOptions struct {
	GroupVersion   string
	Kinds          []string
	ExcludeKinds   []string
	Namespace      string
	IncludeCluster bool
}

func SelectListableObjects(ctx context.Context, cli SchemeClient, opt SelectListableOptions) ([]ListableObject, error) {
	if opt.GroupVersion == "" {
		return nil, fmt.Errorf("group-version is required")
	}
	list, err := cli.ListApiResources(ctx, opt.GroupVersion)
	if err != nil {
		return nil, err
	}
	gvText := list.GroupVersion
	if gvText == "" {
		gvText = opt.GroupVersion
	}
	gv, err := schema.ParseGroupVersion(gvText)
	if err != nil {
		return nil, err
	}

	explicit := len(opt.Kinds) > 0
	matched := map[string]bool{}
	seen := map[string]bool{}
	out := make([]ListableObject, 0)
	for _, item := range list.APIResources {
		if strings.Contains(item.Name, "/") || seen[item.Name] {
			continue
		}
		if explicit {
			hit := false
			for _, kind := range opt.Kinds {
				if APIResourceMatches(item, kind) {
					hit = true
					matched[kind] = true
				}
			}
			if !hit {
				continue
			}
		} else if !APIResourceHasVerb(item, "list") || !APIResourceHasVerb(item, "watch") {
			continue
		}
		if APIResourceExcluded(item, opt.ExcludeKinds) {
			continue
		}
		if opt.Namespace != "" && !item.Namespaced && !opt.IncludeCluster {
			if explicit {
				return nil, fmt.Errorf("%s is cluster-scoped; pass --include-cluster", item.Kind)
			}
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
		apiVersion := version
		if group != "" {
			apiVersion = fmt.Sprintf("%s/%s", group, version)
		}
		obj := map[string]interface{}{
			"kind":       item.Kind,
			"apiVersion": apiVersion,
		}
		name := item.SingularName
		if name == "" {
			name = strings.ToLower(item.Kind)
		}
		so := SchemeObject{
			Name:       name,
			ShortNames: item.ShortNames,
			Object: &unstructured.Unstructured{
				Object: obj,
			},
			ObjectList: &unstructured.UnstructuredList{
				Object: obj,
				Items:  make([]unstructured.Unstructured, 0),
			},
		}
		out = append(out, ListableObject{
			SchemeObject: so,
			Kind:         item.Kind,
			Resource:     item.Name,
			Namespaced:   item.Namespaced,
		})
	}
	if explicit {
		missing := make([]string, 0)
		for _, kind := range opt.Kinds {
			if !matched[kind] {
				missing = append(missing, kind)
			}
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("kind not found: %s", strings.Join(missing, ","))
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no listable resources in %s", opt.GroupVersion)
	}
	return out, nil
}

func SplitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func APIResourceMatches(item metav1.APIResource, token string) bool {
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

func APIResourceExcluded(item metav1.APIResource, exclude []string) bool {
	for _, token := range exclude {
		if APIResourceMatches(item, token) {
			return true
		}
	}
	return false
}

func APIResourceHasVerb(item metav1.APIResource, verb string) bool {
	for _, v := range item.Verbs {
		if v == verb {
			return true
		}
	}
	return false
}
