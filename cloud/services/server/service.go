/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package server

import (
	"errors"

	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/stackitcloud/cluster-api-provider-stackit/cloud/services/shared"
)

// errServerGone indicates that an already-provisioned server is missing in
// STACKIT and must not be recreated with stale bootstrap data.
var errServerGone = errors.New("server gone")

// IsServerGone reports whether err wraps errServerGone.
func IsServerGone(err error) bool {
	return errors.Is(err, errServerGone)
}

// Server describes a STACKIT compute instance in provider-neutral terms.
type Server struct {
	ID               string
	Name             string
	State            string
	PowerStatus      string
	AvailabilityZone string
	Addresses        []Address
}

// Address is an IP or DNS endpoint of a Server.
type Address struct {
	Type    string
	Address string
}

// Well-known server address types matching Cluster API MachineAddress conventions.
// https://cluster-api.sigs.k8s.io/reference/api/crd-api-reference.html?highlight=InternalIP#machineaddress
const (
	AddressTypeInternalIP  = "InternalIP"
	AddressTypeHostname    = "Hostname"
	AddressTypeInternalDNS = "InternalDNS"
)

// RootVolume describes the root disk of a VM.
type RootVolume struct {
	SizeGiB             int
	PerformanceClass    string
	DeleteOnTermination bool
}

// ServerSpec describes the desired state of a STACKIT server.
type ServerSpec struct {
	ID               string
	Name             string
	ImageID          string
	MachineType      string
	AvailabilityZone string
	SSHKeyName       string
	RequireSSHKey    bool
	NetworkID        string
	SecurityGroups   []string
	UserData         []byte
	Tags             map[string]string
	RootVolume       RootVolume
	DisallowRecreate bool
}

// Scope is an interface that provides scope data needed for server reconciliation.
type Scope interface {
	shared.IaaSClientScope
	shared.ReconcileScope
	ServerSpec() ServerSpec
	SetServer(server *Server, created bool)
	ServerGoneResult(err error) (ctrl.Result, error)
}

// Service implements server reconciler.
type Service struct {
	scope Scope
}

// New returns Service from given scope.
func New(scope Scope) *Service {
	return &Service{
		scope: scope,
	}
}
