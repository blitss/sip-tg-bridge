package main

import (
	"errors"
	tg "github.com/amarnathcjd/gogram/telegram"
	"gotgcalls/bridge"
	"strings"
)

func keypad(id string) *tg.ReplyInlineMarkup {
	var keys []tg.KeyboardButton
	for _, r := range "123456789*0#" {
		keys = append(keys, tg.Button.Data(string(r), id+":"+string(r)))
	}
	return tg.NewKeyboard().NewGrid(4, 3, keys...).AddRow(tg.Button.Data("Hang up", id+":end")).Build()
}
func resolveAliases(c *tg.Client, cfg *bridge.Config) error {
	if cfg.Routes == nil {
		cfg.Routes = make(map[int64]string)
	}
	for alias, n := range cfg.Aliases {
		var result *tg.ContactsResolvedPeer
		var err error
		if strings.HasPrefix(alias, "+") {
			result, err = c.ContactsResolvePhone(strings.TrimPrefix(alias, "+"))
		} else {
			result, err = c.ContactsResolveUsername(strings.TrimPrefix(alias, "@"), "")
		}
		if err != nil {
			return err
		}
		peer, ok := result.Peer.(*tg.PeerUser)
		if !ok {
			return errors.New("route must resolve to a user")
		}
		if existing, found := cfg.Routes[peer.UserID]; found && existing != n {
			return errors.New("conflicting routes for same Telegram user")
		}
		cfg.Routes[peer.UserID] = n
		for _, v := range result.Users {
			if u, ok := v.(*tg.UserObj); ok {
				c.Cache.UpdateUser(u)
			}
		}
	}
	return nil
}
