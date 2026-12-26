/*
 * Copyright (C) 2018 The "MysteriumNetwork/node" Authors.
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU General Public License for more details.
 *
 * You should have received a copy of the GNU General Public License
 * along with this program.  If not, see <http://www.gnu.org/licenses/>.
 */

package mysterium

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/mysteriumnetwork/node/config"
	"github.com/mysteriumnetwork/node/core/service"
	"github.com/mysteriumnetwork/node/core/service/servicestate"
	"github.com/mysteriumnetwork/node/identity"
	"github.com/mysteriumnetwork/node/services"
	"github.com/mysteriumnetwork/node/tequilapi/contract"
	"github.com/rs/zerolog/log"

	"github.com/mysteriumnetwork/node/services/datatransfer"
	"github.com/mysteriumnetwork/node/services/dvpn"
	"github.com/mysteriumnetwork/node/services/monitoring"
	"github.com/mysteriumnetwork/node/services/scraping"
	"github.com/mysteriumnetwork/node/services/wireguard"
)

// DefaultProviderNodeOptions returns default options.
func DefaultProviderNodeOptions() *MobileNodeOptions {
	options := DefaultNodeOptionsByNetwork(string(config.Mainnet))
	options.IsProvider = true
	options.TequilapiSecured = true
	return options
}

func (mb *MobileNode) unlockIdentity(adr, passphrase string) string {
	chainID := config.GetInt64(config.FlagChainID)
	id, err := mb.identitySelector.UseOrCreate(adr, passphrase, chainID)
	if err != nil {
		return ""
	}
	return id.Address
}

// StartProvider starts all provider services (provider mode)
func (mb *MobileNode) StartProvider() {
	mb.providerMu.Lock()
	defer mb.providerMu.Unlock()

	providerID := mb.unlockIdentity(
		config.FlagIdentity.Value,
		config.FlagIdentityPassphrase.Value,
	)
	log.Info().Msgf("Unlocked identity: %v", providerID)

	// On the first run this is the default, scraping. A saved empty list means that the user has switched everything off.
	serviceTypes := services.SplitTypes(config.Current.GetString(config.FlagActiveServices.Name))
	if _, ok := config.Current.GetUserConfig()[config.FlagStoppedServices.Name]; ok && len(serviceTypes) == 0 {
		// Only earlier versions saved this setting. Their StopProvider moved the selection there, and lost it if nothing
		// was running.
		serviceTypes = services.SplitTypes(config.Current.GetString(config.FlagStoppedServices.Name))
		if len(serviceTypes) == 0 && config.Current.GetString(contract.TermsProviderAgreed) == "" {
			serviceTypes = []string{scraping.ServiceType}
		}
	}
	// The node page can start and save monitoring, but it cannot be stopped, so it would run on while the provider is
	// stopped. Left out only now, because a list that contains nothing else is not a lost selection.
	serviceTypes = slices.DeleteFunc(serviceTypes, func(serviceType string) bool {
		return serviceType == monitoring.ServiceType
	})

	config.Current.RemoveUser(config.FlagStoppedServices.Name)
	setUserConfigRaw(config.FlagActiveServices.Name, strings.Join(serviceTypes, ","))
	config.Current.SaveUserConfig()

	// set of services to be started
	serviceTypesSet := make(map[string]bool)
	for _, serviceType := range serviceTypes {
		serviceTypesSet[serviceType] = true
	}
	for _, srv := range mb.servicesManager.List(true) {
		if srv.State() == servicestate.Running {
			delete(serviceTypesSet, srv.Type)
		}
	}

	for serviceType := range serviceTypesSet {
		serviceOpts, err := services.GetStartOptions(serviceType)
		if err != nil {
			log.Error().Err(err).Msg("GetStartOptions failed")
			continue
		}

		_, err = mb.servicesManager.Start(identity.Identity{Address: providerID}, serviceType, serviceOpts.AccessPolicyList, serviceOpts.TypeOptions)
		if errors.Is(err, service.ErrUnsupportedServiceType) {
			// It stays selected and must not keep the others from starting.
			log.Error().Err(err).Msgf("Skipping service %q", serviceType)
			continue
		}
		if err != nil {
			log.Error().Err(err).Msg("servicesManager.Start failed")
			return
		}
	}
}

// StopProvider stops all provider services, started by StartProvider. They stay selected for the next StartProvider.
func (mb *MobileNode) StopProvider() {
	mb.providerMu.Lock()
	defer mb.providerMu.Unlock()

	for _, srv := range mb.servicesManager.List(false) {
		// Go on after an error: monitoring, for example, cannot be stopped.
		err := mb.servicesManager.Stop(srv.ID)
		if err != nil && !errors.Is(err, service.ErrNoSuchInstance) {
			log.Error().Err(err).Msg("servicesManager.Stop failed")
		}
	}
}

// SetFlagLauncherVersion sets LauncherVersion flag value, which is reported to Prometheus
func SetFlagLauncherVersion(val string) {
	config.Current.SetDefault(config.FlagLauncherVersion.Name, val)
}

func getAllServiceTypes() []string {
	return []string{wireguard.ServiceType, scraping.ServiceType, datatransfer.ServiceType, dvpn.ServiceType, monitoring.ServiceType}
}

// GetServiceTypes returns all possible service types
func GetServiceTypes() ([]byte, error) {
	result := getAllServiceTypes()
	return json.Marshal(&result)
}

// ServicesState - state of service
type ServicesState struct {
	Service string `json:"id"`
	State   string `json:"state"`
}

// GetAllServicesState returns state of all services
func (mb *MobileNode) GetAllServicesState() ([]byte, error) {
	result := make([]ServicesState, 0)
	for _, srv := range mb.servicesManager.List(true) {
		result = append(result, ServicesState{srv.Type, string(srv.State())})
	}
	return json.Marshal(&result)
}
