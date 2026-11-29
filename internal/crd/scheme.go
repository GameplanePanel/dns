package crd

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupVersion is the API group and version of the DNS resources.
var GroupVersion = schema.GroupVersion{Group: "gameplane.local", Version: "v1alpha1"}

// SchemeBuilder registers the DNS types into a runtime.Scheme.
var SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

// AddToScheme registers the DNS types and their list kinds.
var AddToScheme = SchemeBuilder.AddToScheme

func addKnownTypes(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion,
		&DNSZone{},
		&DNSZoneList{},
		&DNSRecordSet{},
		&DNSRecordSetList{},
	)
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}
