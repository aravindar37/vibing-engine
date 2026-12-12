package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// cmdPing checks connectivity and permissions before seeding: connect, server version, topology, the
// authenticated user's roles, existing databases and sizes, and a small write/read/delete round trip in a
// scratch database (_sim_ping). The URI comes from --uri or the SEED_URI environment variable and is never printed.
func cmdPing(args []string) {
	fs := flag.NewFlagSet("ping", flag.ExitOnError)
	uri := fs.String("uri", "", "connection string (default: $SEED_URI)")
	noWrite := fs.Bool("no-write", false, "skip the write test")
	fs.Parse(args)
	u := *uri
	if u == "" {
		u = os.Getenv("SEED_URI")
	}
	if u == "" {
		fatal(fmt.Errorf("give --uri or set SEED_URI"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	t0 := time.Now()
	cl, err := mongo.Connect(ctx, options.Client().ApplyURI(u).SetAppName("seed-ping").SetServerSelectionTimeout(30*time.Second))
	fatal(err)
	defer cl.Disconnect(context.Background())
	admin := cl.Database("admin")
	if err := cl.Ping(ctx, nil); err != nil {
		fatal(fmt.Errorf("ping failed: %w", err))
	}
	fmt.Printf("connected, first ping %s\n", time.Since(t0).Round(time.Millisecond))

	var hello bson.M
	if err := admin.RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello); err == nil {
		fmt.Printf("replica set %v, hosts %v, maxWireVersion %v\n", hello["setName"], hello["hosts"], hello["maxWireVersion"])
	}
	var bi bson.M
	if err := admin.RunCommand(ctx, bson.D{{Key: "buildInfo", Value: 1}}).Decode(&bi); err == nil {
		fmt.Printf("server version %v\n", bi["version"])
	}
	var cs bson.M
	if err := admin.RunCommand(ctx, bson.D{{Key: "connectionStatus", Value: 1}, {Key: "showPrivileges", Value: false}}).Decode(&cs); err == nil {
		if ai, ok := cs["authInfo"].(bson.M); ok {
			fmt.Printf("authenticated users %v\nroles %v\n", ai["authenticatedUsers"], ai["authenticatedUserRoles"])
		}
	}
	var ld bson.M
	if err := admin.RunCommand(ctx, bson.D{{Key: "listDatabases", Value: 1}}).Decode(&ld); err != nil {
		fmt.Println("listDatabases:", err)
	} else {
		fmt.Printf("databases: total size %v bytes\n", ld["totalSize"])
		if dbs, ok := ld["databases"].(bson.A); ok {
			var names []string
			for _, d := range dbs {
				if m, ok := d.(bson.M); ok {
					names = append(names, fmt.Sprintf("%v(%v)", m["name"], m["sizeOnDisk"]))
				}
			}
			fmt.Printf("  %d databases: %s\n", len(names), strings.Join(names[:min(len(names), 25)], " "))
		}
	}
	if *noWrite {
		return
	}
	c := cl.Database("_sim_ping").Collection("ping")
	t1 := time.Now()
	if _, err := c.InsertOne(ctx, bson.D{{Key: "_id", Value: "ping"}, {Key: "at", Value: time.Now()}}); err != nil {
		if !mongo.IsDuplicateKeyError(err) {
			fatal(fmt.Errorf("write test failed: %w", err))
		}
	}
	var got bson.M
	if err := c.FindOne(ctx, bson.D{{Key: "_id", Value: "ping"}}).Decode(&got); err != nil {
		fatal(fmt.Errorf("read test failed: %w", err))
	}
	if err := cl.Database("_sim_ping").Drop(ctx); err != nil {
		fatal(fmt.Errorf("cleanup of _sim_ping failed: %w", err))
	}
	fmt.Printf("write, read and drop of a scratch database OK (%s)\n", time.Since(t1).Round(time.Millisecond))
}
