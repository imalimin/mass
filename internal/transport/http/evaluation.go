package httptransport

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"strconv"

	"github.com/imalimin/mass/internal/app/evaluation"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/storage"
)

func registerEvaluation(register func(string, bool, endpoint), options IdentityOptions, query func(*http.Request, identity.User) (identity.Query, int, string, error)) {
	svc := options.Evaluation
	if svc == nil {
		return
	}
	base := "/api/v1/spaces/{space_id}/evaluation"
	register("POST "+base+"/images", true, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		var b struct {
			Name      string `json:"name"`
			MediaType string `json:"media_type"`
			Content   string `json:"content_base64"`
		}
		if err := decodeCatalog(w, r, &b, 32<<20); err != nil {
			return err
		}
		raw, err := base64.StdEncoding.Strict().DecodeString(b.Content)
		if err != nil {
			return identity.ErrInvalid
		}
		img, err := svc.UploadImage(r.Context(), u.ID, r.PathValue("space_id"), b.Name, b.MediaType, bytes.NewReader(raw))
		if err != nil {
			return err
		}
		writeJSON(w, 201, img)
		return nil
	})
	register("POST "+base+"/images/import-url", true, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		var b struct {
			URL string `json:"url"`
		}
		if err := decodeCatalog(w, r, &b, 16<<10); err != nil {
			return err
		}
		img, err := svc.ImportImageFromURL(r.Context(), u.ID, r.PathValue("space_id"), b.URL)
		if err != nil {
			return err
		}
		writeJSON(w, 201, img)
		return nil
	})
	register("GET "+base+"/images/{filename}", true, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		space := r.PathValue("space_id")
		reader, mediaType, err := svc.OpenImage(r.Context(), u.ID, space, r.PathValue("filename"))
		if err != nil {
			return err
		}
		defer reader.Close()
		sessionCookie := ""
		if c, cookieErr := r.Cookie("mass_session"); cookieErr == nil {
			sessionCookie = c.Value
		}
		check := func(ctx context.Context) error {
			if _, err := options.Service.Me(ctx, sessionCookie); err != nil {
				return err
			}
			return options.Service.CheckAccess(ctx, u.ID, space)
		}
		if err = check(r.Context()); err != nil {
			return err
		}
		w.Header().Set("Content-Type", mediaType)
		w.Header().Set("Content-Disposition", "inline")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "private, max-age=86400")
		w.WriteHeader(200)
		_ = copyAuthorized(r.Context(), w, reader, check)
		return nil
	})
	register("GET "+base+"/datasets", true, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		q, n, scope, err := query(r, u)
		if err != nil {
			return err
		}
		items, err := svc.Repo.EvaluationDatasets(r.Context(), u.ID, r.PathValue("space_id"), q)
		if err != nil {
			return err
		}
		writeJSON(w, 200, identity.Paginate(options.Service, scope, items, n, func(v evaluation.Dataset) string { return v.ID }))
		return nil
	})
	save := func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		var in evaluation.DatasetInput
		if err := decodeCatalog(w, r, &in, 1<<20); err != nil {
			return err
		}
		v, err := svc.SaveDataset(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("dataset_id"), in)
		if err != nil {
			return err
		}
		writeJSON(w, 201, v)
		return nil
	}
	register("POST "+base+"/datasets", true, save)
	register("POST "+base+"/datasets/{dataset_id}/versions", true, save)
	read := func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		var version int64
		if value := r.PathValue("version"); value != "" {
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || n < 1 {
				return identity.ErrInvalid
			}
			version = n
		}
		if !storage.ValidShortID(r.PathValue("dataset_id")) {
			return identity.ErrInvalid
		}
		v, err := svc.Repo.EvaluationDataset(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("dataset_id"), version)
		if err != nil {
			return err
		}
		writeJSON(w, 200, v)
		return nil
	}
	register("GET "+base+"/datasets/{dataset_id}", true, read)
	register("GET "+base+"/datasets/{dataset_id}/versions/{version}", true, read)
	register("POST "+base+"/experiments", true, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		var in evaluation.ExperimentInput
		if err := decodeBody(w, r, &in); err != nil {
			return err
		}
		v, err := svc.CreateExperiment(r.Context(), u.ID, r.PathValue("space_id"), in)
		if err != nil {
			return err
		}
		writeJSON(w, 202, v)
		return nil
	})
	register("GET "+base+"/experiments", true, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		q, n, scope, err := query(r, u)
		if err != nil {
			return err
		}
		items, err := svc.Experiments(r.Context(), u.ID, r.PathValue("space_id"), q)
		if err != nil {
			return err
		}
		writeJSON(w, 200, identity.Paginate(options.Service, scope, items, n, func(v evaluation.Experiment) string { return v.ID }))
		return nil
	})
	register("GET "+base+"/experiments/{experiment_id}", true, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		v, err := svc.Experiment(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("experiment_id"))
		if err != nil {
			return err
		}
		writeJSON(w, 200, v)
		return nil
	})
	register("GET "+base+"/experiments/{experiment_id}/cases", true, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		q, n, scope, err := query(r, u)
		if err != nil {
			return err
		}
		after := 0
		if q.After != "" {
			after, err = strconv.Atoi(q.After)
			if err != nil || after < 0 {
				return identity.ErrInvalid
			}
		}
		items, err := svc.Cases(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("experiment_id"))
		if err != nil {
			return err
		}
		filtered := []evaluation.CaseView{}
		for _, v := range items {
			if v.Ordinal > after {
				filtered = append(filtered, v)
			}
			if len(filtered) >= q.Limit {
				break
			}
		}
		writeJSON(w, 200, identity.Paginate(options.Service, scope, filtered, n, func(v evaluation.CaseView) string { return strconv.Itoa(v.Ordinal) }))
		return nil
	})
	register("GET "+base+"/experiments/{experiment_id}/cases/{ordinal}", true, func(w http.ResponseWriter, r *http.Request, u identity.User) error {
		ordinal, err := strconv.Atoi(r.PathValue("ordinal"))
		if err != nil || ordinal < 1 {
			return identity.ErrInvalid
		}
		items, err := svc.Cases(r.Context(), u.ID, r.PathValue("space_id"), r.PathValue("experiment_id"))
		if err != nil {
			return err
		}
		if ordinal > len(items) {
			return identity.ErrNotFound
		}
		writeJSON(w, 200, items[ordinal-1])
		return nil
	})
}
