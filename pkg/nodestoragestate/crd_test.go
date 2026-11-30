package nodestoragestate

import (
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// CRD 스키마의 필드 이름과 Go 타입(json 태그)이 같은지 확인한다. 스케줄러 사본도 같은 테스트를 갖는다.

const crdPath = "../../deployments/crd/nodestoragestates.apollo.keti.re.kr.yaml"

func schemaPaths(prefix string, node map[string]interface{}, out map[string]bool) {
	if items, ok := node["items"].(map[string]interface{}); ok {
		schemaPaths(prefix+"[]", items, out)
	}
	props, _ := node["properties"].(map[string]interface{})
	for name, raw := range props {
		p := prefix + "." + name
		out[p] = true
		if child, ok := raw.(map[string]interface{}); ok {
			schemaPaths(p, child, out)
		}
	}
}

func typePaths(prefix string, t reflect.Type, out map[string]bool) {
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t.Kind() == reflect.Slice {
		typePaths(prefix+"[]", t.Elem(), out)
		return
	}
	if t.Kind() != reflect.Struct || t.PkgPath() == "k8s.io/apimachinery/pkg/apis/meta/v1" {
		return
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := strings.Split(f.Tag.Get("json"), ",")[0]
		if tag == "-" {
			continue
		}
		if tag == "" && f.Anonymous {
			typePaths(prefix, f.Type, out)
			continue
		}
		p := prefix + "." + tag
		out[p] = true
		typePaths(p, f.Type, out)
	}
}

func sortedKeys(m map[string]bool) []string {
	var s []string
	for k := range m {
		s = append(s, k)
	}
	sort.Strings(s)
	return s
}

func TestCRDMatchesGoTypes(t *testing.T) {
	b, err := os.ReadFile(crdPath)
	if err != nil {
		t.Fatal(err)
	}
	var crd map[string]interface{}
	if err := yaml.Unmarshal(b, &crd); err != nil {
		t.Fatal(err)
	}
	spec := crd["spec"].(map[string]interface{})
	if spec["group"] != Group || spec["scope"] != "Cluster" {
		t.Fatalf("group/scope: %v %v", spec["group"], spec["scope"])
	}
	names := spec["names"].(map[string]interface{})
	if names["kind"] != Kind || names["plural"] != Resource {
		t.Fatalf("names: %v", names)
	}
	v := spec["versions"].([]interface{})[0].(map[string]interface{})
	if v["name"] != Version {
		t.Fatalf("version %v", v["name"])
	}
	root := v["schema"].(map[string]interface{})["openAPIV3Schema"].(map[string]interface{})
	props := root["properties"].(map[string]interface{})
	crdFields := map[string]bool{}
	for _, top := range []string{"spec", "status"} {
		schemaPaths("."+top, props[top].(map[string]interface{}), crdFields)
	}
	goFields := map[string]bool{}
	typePaths(".spec", reflect.TypeOf(NodeStorageStateSpec{}), goFields)
	typePaths(".status", reflect.TypeOf(NodeStorageStateStatus{}), goFields)
	if !reflect.DeepEqual(crdFields, goFields) {
		t.Fatalf("CRD fields != Go fields\nCRD: %v\nGo:  %v", sortedKeys(crdFields), sortedKeys(goFields))
	}
}
