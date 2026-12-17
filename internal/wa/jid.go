package wa

import (
	"context"

	"go.mau.fi/whatsmeow/types"
)

// SelfJID returns the bot's non-AD phone-number JID.
func (c *Client) SelfJID() types.JID {
	if st := c.Store(); st != nil {
		return st.GetJID().ToNonAD()
	}
	return types.JID{}
}

// SelfLID returns the bot's non-AD LID.
func (c *Client) SelfLID() types.JID {
	if st := c.Store(); st != nil {
		return st.GetLID().ToNonAD()
	}
	return types.JID{}
}

// SelfCanonicalJID returns the bot's LID when available, falling back to its
// phone-number JID on older device stores.
func (c *Client) SelfCanonicalJID() types.JID {
	if lid := c.SelfLID(); !lid.IsEmpty() {
		return lid
	}
	return c.SelfJID()
}

// IsMe reports whether jid matches either the bot's LID or its phone-number JID.
func (c *Client) IsMe(jid types.JID) bool {
	if jid.IsEmpty() {
		return false
	}
	norm := jid.ToNonAD()
	if norm.Server == types.HiddenUserServer {
		return !c.SelfLID().IsEmpty() && c.SelfLID() == norm
	}
	if norm.Server == types.DefaultUserServer {
		return !c.SelfJID().IsEmpty() && c.SelfJID() == norm
	}
	return false
}

// CanonicalUserJID normalizes a user JID to a non-AD @lid whenever whatsmeow's
// LID store knows the mapping, falling back to the non-AD input JID on miss.
// All database contact lookups should go through this helper so PN and LID
// traffic do not split into duplicate contact rows.
func (c *Client) CanonicalUserJID(ctx context.Context, jid types.JID) types.JID {
	if jid.IsEmpty() {
		return types.JID{}
	}
	norm := jid.ToNonAD()
	if norm.Server != types.DefaultUserServer {
		return norm
	}
	if st := c.Store(); st != nil && st.LIDs != nil {
		lid, err := st.LIDs.GetLIDForPN(ctx, norm)
		if err == nil && !lid.IsEmpty() && lid.User != "" {
			return lid.ToNonAD()
		}
	}
	return norm
}

// SendableChatJID returns the JID to pass to whatsmeow SendMessage/BuildEdit.
// Group JIDs pass through unchanged; @lid DM JIDs are translated back to PN
// when known so messages render reliably on all linked WhatsApp devices.
func (c *Client) SendableChatJID(ctx context.Context, chat types.JID) types.JID {
	norm := chat.ToNonAD()
	if norm.Server != types.HiddenUserServer {
		return norm
	}
	if st := c.Store(); st != nil && st.LIDs != nil {
		pn, err := st.LIDs.GetPNForLID(ctx, norm)
		if err == nil && !pn.IsEmpty() && pn.User != "" {
			return pn.ToNonAD()
		}
	}
	return norm
}

// ResolveManyToLID resolves a batch of phone-number JIDs to their @lid equivalents.
func (c *Client) ResolveManyToLID(ctx context.Context, pns []types.JID) (map[types.JID]types.JID, error) {
	if len(pns) == 0 {
		return map[types.JID]types.JID{}, nil
	}
	st := c.Store()
	if st == nil || st.LIDs == nil {
		return map[types.JID]types.JID{}, nil
	}
	seen := make(map[types.JID]struct{}, len(pns))
	unique := make([]types.JID, 0, len(pns))
	for _, j := range pns {
		norm := j.ToNonAD()
		if norm.Server != types.DefaultUserServer || norm.User == "" {
			continue
		}
		if _, ok := seen[norm]; !ok {
			seen[norm] = struct{}{}
			unique = append(unique, norm)
		}
	}
	if len(unique) == 0 {
		return map[types.JID]types.JID{}, nil
	}
	return st.LIDs.GetManyLIDsForPNs(ctx, unique)
}

// IsSameUser checks whether the sender of info matches target regardless of
// whether either side is represented as @lid or @s.whatsapp.net.
func (c *Client) IsSameUser(ctx context.Context, info types.MessageInfo, target types.JID) bool {
	if target.IsEmpty() || target.User == "" {
		return false
	}
	targetNorm := target.ToNonAD()
	targetCanon := c.CanonicalUserJID(ctx, targetNorm)

	candidates := []types.JID{
		info.Sender.ToNonAD(),
		info.SenderAlt.ToNonAD(),
		c.CanonicalUserJID(ctx, info.Sender),
		c.CanonicalUserJID(ctx, info.SenderAlt),
	}
	for _, cand := range candidates {
		if cand.IsEmpty() {
			continue
		}
		if cand == targetNorm || cand == targetCanon {
			return true
		}
	}
	return false
}
