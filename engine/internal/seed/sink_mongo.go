package seed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Cred is one entry of a credentials file: either a full uri, or username and password to combine with a URI template.
type Cred struct {
	URI      string `json:"uri"`
	Username string `json:"username"`
	Password string `json:"password"`
}

type MongoConfig struct {
	URI         string          // one URI for every app (a user that can write all app databases)
	URITemplate string          // for creds with username/password: {user} {pass} {app} {db}
	Creds       map[string]Cred // per-app credentials, keyed by app id
	MaxPool     uint64
}

func LoadCreds(path string) (map[string]Cred, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	m := map[string]Cred{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return m, nil
}

type MongoSink struct{ cfg MongoConfig }

func NewMongoSink(cfg MongoConfig) *MongoSink {
	if cfg.MaxPool == 0 {
		cfg.MaxPool = 8
	}
	return &MongoSink{cfg: cfg}
}

func (s *MongoSink) uriFor(appID, db string) (string, error) {
	if c, ok := s.cfg.Creds[appID]; ok {
		if c.URI != "" {
			return c.URI, nil
		}
		if s.cfg.URITemplate == "" {
			return "", fmt.Errorf("%s: credentials have no uri and no --uri-template was given", appID)
		}
		r := strings.NewReplacer("{user}", url.QueryEscape(c.Username), "{pass}", url.QueryEscape(c.Password), "{app}", appID, "{db}", db)
		return r.Replace(s.cfg.URITemplate), nil
	}
	if s.cfg.URI != "" {
		return s.cfg.URI, nil
	}
	return "", fmt.Errorf("%s: no credentials (give --creds or --uri)", appID)
}

func (s *MongoSink) OpenApp(ctx context.Context, appID, db string) (AppSink, error) {
	uri, err := s.uriFor(appID, db)
	if err != nil {
		return nil, err
	}
	opts := options.Client().ApplyURI(uri).SetAppName("seed-" + appID).SetMaxPoolSize(s.cfg.MaxPool).
		SetServerSelectionTimeout(30 * time.Second).SetConnectTimeout(20 * time.Second)
	cl, err := mongo.Connect(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("%s: connect: %w", appID, err)
	}
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := cl.Ping(pctx, nil); err != nil {
		_ = cl.Disconnect(ctx)
		return nil, fmt.Errorf("%s: ping: %w", appID, err)
	}
	return &mongoApp{cl: cl, db: cl.Database(db)}, nil
}

type mongoApp struct {
	cl *mongo.Client
	db *mongo.Database
}

func (m *mongoApp) ExistingCount(ctx context.Context, coll string) (int64, error) {
	return m.db.Collection(coll).EstimatedDocumentCount(ctx)
}

func (m *mongoApp) Drop(ctx context.Context, coll string) error {
	return m.db.Collection(coll).Drop(ctx)
}

func isDupOnly(err error) bool {
	var bwe mongo.BulkWriteException
	if errors.As(err, &bwe) {
		if bwe.WriteConcernError != nil || len(bwe.WriteErrors) == 0 {
			return false
		}
		for _, we := range bwe.WriteErrors {
			if we.Code != 11000 {
				return false
			}
		}
		return true
	}
	return false
}

func (m *mongoApp) Insert(ctx context.Context, coll string, docs []any) error {
	_, err := m.db.Collection(coll).InsertMany(ctx, docs, options.InsertMany().SetOrdered(false))
	if err != nil && isDupOnly(err) {
		return nil
	}
	return err
}

func (m *mongoApp) IndexNames(ctx context.Context, coll string) ([]string, error) {
	specs, err := m.db.Collection(coll).Indexes().ListSpecifications(ctx)
	if err != nil {
		var ce mongo.CommandError
		if errors.As(err, &ce) && ce.Code == 26 { // namespace not found
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, s := range specs {
		out = append(out, s.Name)
	}
	return out, nil
}

func (m *mongoApp) SyncIndexes(ctx context.Context, coll string, want []IndexSpec, dropExtra bool) (created, dropped []string, err error) {
	have, err := m.IndexNames(ctx, coll)
	if err != nil {
		return nil, nil, err
	}
	hv := map[string]bool{}
	for _, n := range have {
		hv[n] = true
	}
	wantNames := map[string]bool{"_id_": true}
	var models []mongo.IndexModel
	for _, ix := range want {
		wantNames[ix.Name()] = true
		if hv[ix.Name()] {
			continue
		}
		keys := bson.D{}
		for i, k := range ix.Keys {
			d := int32(1)
			if ix.Desc[i] {
				d = -1
			}
			keys = append(keys, bson.E{Key: k, Value: d})
		}
		models = append(models, mongo.IndexModel{Keys: keys, Options: options.Index().SetName(ix.Name())})
	}
	if dropExtra {
		for _, n := range have {
			if !wantNames[n] {
				if _, err := m.db.Collection(coll).Indexes().DropOne(ctx, n); err != nil {
					return created, dropped, fmt.Errorf("drop index %s: %w", n, err)
				}
				dropped = append(dropped, n)
			}
		}
	}
	if len(models) > 0 {
		created, err = m.db.Collection(coll).Indexes().CreateMany(ctx, models)
		if err != nil {
			return created, dropped, err
		}
	}
	return created, dropped, nil
}

const manifestColl = "_sim_seed"

func (m *mongoApp) WriteManifest(ctx context.Context, mf *Manifest) error {
	_, err := m.db.Collection(manifestColl).ReplaceOne(ctx, bson.D{{Key: "_id", Value: "seed"}}, mf, options.Replace().SetUpsert(true))
	return err
}

func (m *mongoApp) ReadManifest(ctx context.Context) (*Manifest, error) {
	var mf Manifest
	err := m.db.Collection(manifestColl).FindOne(ctx, bson.D{{Key: "_id", Value: "seed"}}).Decode(&mf)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	return &mf, err
}

func (m *mongoApp) Close(ctx context.Context) { _ = m.cl.Disconnect(ctx) }
