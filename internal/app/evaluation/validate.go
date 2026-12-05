package evaluation

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

const (
	maxPartsPerTurn  = 16
	maxTurnTextBytes = 256 << 10
)

var keyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

func ValidateDataset(in DatasetInput) error {
	return ValidateDatasetForSpace("", in)
}

func ValidateDatasetForSpace(space string, in DatasetInput) error {
	if !utf8.ValidString(in.Name) || strings.TrimSpace(in.Name) != in.Name || utf8.RuneCountInString(in.Name) < 1 || utf8.RuneCountInString(in.Name) > 100 || strings.ContainsAny(in.Name, "\x00\r\n") || in.Cases == nil || len(in.Cases) > 100 {
		return identity.ErrInvalid
	}
	for _, c := range in.Cases {
		if len(c.Turns) < 1 || len(c.Turns) > 10 {
			return identity.ErrInvalid
		}
		for _, turn := range c.Turns {
			if len(turn.Content) < 1 || len(turn.Content) > maxPartsPerTurn {
				return identity.ErrInvalid
			}
			hasText := false
			textBytes := 0
			imageCount := 0
			for _, p := range turn.Content {
				switch p.Type {
				case "text":
					if p.ImageURL != nil || p.VideoURL != nil || !utf8.ValidString(p.Text) {
						return identity.ErrInvalid
					}
					textBytes += len(p.Text)
					if textBytes > maxTurnTextBytes {
						return identity.ErrInvalid
					}
					if strings.TrimSpace(p.Text) != "" {
						hasText = true
					}
				case "image_url":
					if p.Text != "" || p.VideoURL != nil || p.ImageURL == nil || !ValidateImageURL(space, p.ImageURL.URL) {
						return identity.ErrInvalid
					}
					imageCount++
					if imageCount > run.MaxImagesPerTurn {
						return identity.ErrInvalid
					}
				case "video_url":
					return identity.ErrCapability
				default:
					return identity.ErrInvalid
				}
			}
			if !hasText && imageCount == 0 {
				return identity.ErrInvalid
			}
		}
	}
	return nil
}
func validateExperiment(in ExperimentInput) error {
	const maxStoredConcurrency = 1<<16 - 1 // evaluation_experiments.concurrency is SMALLINT UNSIGNED.
	if !storage.ValidShortID(in.DatasetID) || !storage.ValidShortID(in.AgentID) || !storage.ValidID(in.AgentVersionID) || !keyPattern.MatchString(in.Key) || in.Concurrency < 1 || in.Concurrency > maxStoredConcurrency {
		return identity.ErrInvalid
	}
	return nil
}
