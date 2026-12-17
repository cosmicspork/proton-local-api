package mail

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/ProtonMail/go-proton-api"

	"github.com/cosmicspork/proton-local-api/internal/session"
)

// Label writes: creating, renaming, recolouring and deleting user labels,
// applying or removing one on a message, and moving a message to Archive.
// They go through the session's write gate like drafts. Only user labels
// (type "label") are changed, applied or removed here; system labels and
// folders are refused, so no request moves mail to Trash or Spam or out of
// a folder. Archive is the one system label a message can be moved to.

var (
	// ErrInvalidLabel is returned for a label that cannot be created or
	// changed as given.
	ErrInvalidLabel = errors.New("invalid label")
	// ErrNotUserLabel is returned for a system label or folder where a user
	// label is required.
	ErrNotUserLabel = errors.New("not a user label: only labels you created can be changed, applied or removed")
	// ErrRefused is returned when Proton answers a label action but refuses
	// it for the message, as for an unknown message ID.
	ErrRefused = errors.New("proton refused the label action")
)

// defaultLabelColor is used when a new label names no colour; it is one of
// the colours Proton's web client offers.
const defaultLabelColor = "#8080FF"

// maxLabelName is Proton's limit on a label name, in characters.
const maxLabelName = 100

var labelColor = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)

// NewLabel is a label as a reader creates it.
type NewLabel struct {
	Name  string `json:"name"`
	Color string `json:"color"`
}

// LabelChange renames or recolours a label. A field left out stays as it is.
type LabelChange struct {
	Name  *string `json:"name"`
	Color *string `json:"color"`
}

// LabelWriter is the session's write gate for labels (session.Manager).
type LabelWriter interface {
	CreateLabel(ctx context.Context, req proton.CreateLabelReq) (proton.Label, error)
	UpdateLabel(ctx context.Context, labelID string, req proton.UpdateLabelReq) (proton.Label, error)
	DeleteLabel(ctx context.Context, labelID string) error
	LabelMessages(ctx context.Context, messageIDs []string, labelID string) error
	UnlabelMessages(ctx context.Context, messageIDs []string, labelID string) error
}

// CreateLabel creates a top-level user label.
func (s *Service) CreateLabel(ctx context.Context, in NewLabel) (*Label, error) {
	w, err := s.labelWriter()
	if err != nil {
		return nil, err
	}

	name, color, err := checkLabel(in.Name, in.Color)
	if err != nil {
		return nil, err
	}

	if color == "" {
		color = defaultLabelColor
	}

	l, err := w.CreateLabel(ctx, proton.CreateLabelReq{Name: name, Color: color, Type: proton.LabelTypeLabel})
	if err != nil {
		return nil, err
	}

	return toLabel(l), nil
}

// UpdateLabel renames or recolours a user label.
func (s *Service) UpdateLabel(ctx context.Context, labelID string, in LabelChange) (*Label, error) {
	w, err := s.labelWriter()
	if err != nil {
		return nil, err
	}

	cur, err := s.userLabel(ctx, labelID)
	if err != nil {
		return nil, err
	}

	name, color := cur.Name, cur.Color
	if in.Name != nil {
		name = *in.Name
	}

	if in.Color != nil {
		color = *in.Color
	}

	if name, color, err = checkLabel(name, color); err != nil {
		return nil, err
	}

	l, err := w.UpdateLabel(ctx, labelID, proton.UpdateLabelReq{Name: name, Color: color})
	if err != nil {
		return nil, err
	}

	return toLabel(l), nil
}

// DeleteLabel deletes a user label. Proton takes it off every message; no
// message is deleted.
func (s *Service) DeleteLabel(ctx context.Context, labelID string) error {
	w, err := s.labelWriter()
	if err != nil {
		return err
	}

	if _, err := s.userLabel(ctx, labelID); err != nil {
		return err
	}

	return w.DeleteLabel(ctx, labelID)
}

// ApplyLabel puts a user label on a message. Applying a label it already has
// changes nothing.
func (s *Service) ApplyLabel(ctx context.Context, messageID, labelID string) error {
	w, err := s.labelWriter()
	if err != nil {
		return err
	}

	if _, err := s.userLabel(ctx, labelID); err != nil {
		return err
	}

	return refused(w.LabelMessages(ctx, []string{messageID}, labelID))
}

// RemoveLabel takes a user label off a message. Removing a label it does not
// have changes nothing.
func (s *Service) RemoveLabel(ctx context.Context, messageID, labelID string) error {
	w, err := s.labelWriter()
	if err != nil {
		return err
	}

	if _, err := s.userLabel(ctx, labelID); err != nil {
		return err
	}

	return refused(w.UnlabelMessages(ctx, []string{messageID}, labelID))
}

// Archive moves a message to Archive, out of whichever folder holds it; its
// labels stay. Archiving an archived message changes nothing.
func (s *Service) Archive(ctx context.Context, messageID string) error {
	w, err := s.labelWriter()
	if err != nil {
		return err
	}

	return refused(w.LabelMessages(ctx, []string{messageID}, proton.ArchiveLabel))
}

func (s *Service) labelWriter() (LabelWriter, error) {
	lw, ok := s.w.(LabelWriter)
	if !ok {
		return nil, session.ErrWritesDisabled
	}

	if _, _, err := s.unsealed(); err != nil {
		return nil, err
	}

	return lw, nil
}

// userLabel returns the user label labelID, asking Proton rather than the
// event-fed cache, so a label deleted moments ago is not changed.
func (s *Service) userLabel(ctx context.Context, labelID string) (proton.Label, error) {
	client, _, err := s.unsealed()
	if err != nil {
		return proton.Label{}, err
	}

	labels, err := client.GetLabels(ctx, proton.LabelTypeSystem, proton.LabelTypeFolder, proton.LabelTypeLabel)
	if err != nil {
		return proton.Label{}, err
	}

	for _, l := range labels {
		if l.ID != labelID {
			continue
		}

		if l.Type != proton.LabelTypeLabel {
			return proton.Label{}, fmt.Errorf("%w: %s is a %s", ErrNotUserLabel, labelID, labelType(l.Type))
		}

		return l, nil
	}

	return proton.Label{}, fmt.Errorf("%w: label %s", ErrNotFound, labelID)
}

// refused marks a label action Proton refused per message: the library
// reports those as plain errors, not as an API error.
func refused(err error) error {
	var apiErr *proton.APIError
	if err == nil || errors.As(err, &apiErr) || errors.Is(err, session.ErrWritesDisabled) ||
		errors.Is(err, session.ErrSealed) || errors.Is(err, session.ErrLoggedOut) ||
		errors.Is(err, session.ErrSystemLabel) || errors.Is(err, session.ErrInvalidID) {
		return err
	}

	return fmt.Errorf("%w: %w", ErrRefused, err)
}

func checkLabel(name, color string) (string, string, error) {
	name = strings.TrimSpace(name)

	switch {
	case name == "":
		return "", "", fmt.Errorf("%w: a name is required", ErrInvalidLabel)
	case utf8.RuneCountInString(name) > maxLabelName:
		return "", "", fmt.Errorf("%w: the name is over %d characters", ErrInvalidLabel, maxLabelName)
	case color != "" && !labelColor.MatchString(color):
		return "", "", fmt.Errorf("%w: colour must be #RRGGBB", ErrInvalidLabel)
	}

	return name, strings.ToUpper(color), nil
}

func toLabel(l proton.Label) *Label {
	return &Label{ID: l.ID, Name: l.Name, Color: l.Color, Type: labelType(l.Type)}
}
