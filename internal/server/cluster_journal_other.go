//go:build !linux

package server

import "errors"

type gatewayJournal struct{}

var errJournalUnsupported = errors.New("gateway quota journal requires Linux")

func openGatewayJournal(path, epoch, revision string) (*gatewayJournal, error) {
	return nil, errJournalUnsupported
}

func (*gatewayJournal) save(string, clusterTicket) error  { return errJournalUnsupported }
func (*gatewayJournal) remove(string) error               { return errJournalUnsupported }
func (*gatewayJournal) pending() map[string]clusterTicket { return nil }
func (*gatewayJournal) close() error                      { return errJournalUnsupported }
