package store_test

import (
	"reflect"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Every field UpdateWorkspaceParams has is copied from the Workspace field of the same name.
func TestUpdateParamsCopyEveryColumn(t *testing.T) {
	var w store.Workspace
	wv := reflect.ValueOf(&w).Elem()
	for i := 0; i < wv.NumField(); i++ { // a distinct non-zero value in every field
		f := wv.Field(i)
		switch f.Kind() {
		case reflect.Ptr:
			p := reflect.New(f.Type().Elem())
			switch p.Elem().Kind() {
			case reflect.Int64:
				p.Elem().SetInt(int64(i + 1))
			case reflect.String:
				p.Elem().SetString("v")
			}
			f.Set(p)
		case reflect.Int64:
			f.SetInt(int64(i + 1))
		case reflect.String:
			f.SetString("v")
		}
	}
	pv := reflect.ValueOf(w.UpdateParams())
	for i := 0; i < pv.NumField(); i++ {
		name := pv.Type().Field(i).Name
		src := wv.FieldByName(name)
		if !src.IsValid() {
			t.Errorf("Workspace has no field %s", name)
			continue
		}
		if !reflect.DeepEqual(pv.Field(i).Interface(), src.Interface()) || pv.Field(i).IsZero() {
			t.Errorf("UpdateParams does not copy %s", name)
		}
	}
}
