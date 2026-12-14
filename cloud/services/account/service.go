/*
SPDX-FileCopyrightText: 2025 Outscale SAS <opensource@outscale.com>

SPDX-License-Identifier: BSD-3-Clause
*/
package account

import (
	"context"
	"errors"

	"github.com/outscale/osc-sdk-go/services/osc/v3"

	"github.com/outscale/cluster-api-provider-outscale/cloud/tenant"
	"github.com/outscale/goutils/sdk/ptr"
)

//go:generate ../../../bin/mockgen -destination mock_account/account_mock.go -package mock_account -source ./service.go
type Servicer interface {
	GetAccountID(ctx context.Context) (string, error)
}

type Service struct {
	tenant tenant.Tenant
}

func NewService(t tenant.Tenant) *Service {
	return &Service{
		tenant: t,
	}
}

func (s *Service) GetAccountID(ctx context.Context) (string, error) {
	resp, err := s.tenant.Client().ReadAccounts(ctx, osc.ReadAccountsRequest{})
	if err != nil {
		return "", err
	}
	if len(ptr.From(resp.Accounts)) != 1 {
		return "", errors.New("unable to get account ID")
	}
	return ptr.From(ptr.From(resp.Accounts)[0].AccountId), nil
}

var _ Servicer = (*Service)(nil)
