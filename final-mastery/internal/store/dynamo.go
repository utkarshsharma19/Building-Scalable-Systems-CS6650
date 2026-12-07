package store

import (
	"context"
	"errors"
	"strconv"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Dynamo stores metadata in three DynamoDB tables:
//
//	albums        PK album_id
//	photos        PK photo_id                (album_id, seq, status, s3_key)
//
// photos is keyed by photo_id (not album_id) so a burst of uploads to
// one album spreads over many partitions instead of one hot partition.
//
//	album_counters PK album_id               (seq = last assigned photo seq)
//
// All reads are strongly consistent so a GET right after PUT/DELETE
// always sees the write, no matter which instance served it.
type Dynamo struct {
	db       *dynamodb.Client
	albums   string
	photos   string
	counters string
	seq      *SeqBatcher
}

func NewDynamo(db *dynamodb.Client, albums, photos, counters string) *Dynamo {
	d := &Dynamo{db: db, albums: albums, photos: photos, counters: counters}
	d.seq = NewSeqBatcher(d.addSeq)
	return d
}

// Warm opens about n connections to DynamoDB by sending n cheap reads at
// once, so the next burst of real requests does not pay for TLS handshakes.
func (d *Dynamo) Warm(ctx context.Context, n int) {
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = d.db.GetItem(ctx, &dynamodb.GetItemInput{
				TableName: &d.counters,
				Key:       map[string]types.AttributeValue{"album_id": s("__warmup__")},
			})
		}()
	}
	wg.Wait()
}

func s(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }
func n(v int64) types.AttributeValue {
	return &types.AttributeValueMemberN{Value: strconv.FormatInt(v, 10)}
}

func getS(item map[string]types.AttributeValue, k string) string {
	if v, ok := item[k].(*types.AttributeValueMemberS); ok {
		return v.Value
	}
	return ""
}

func getN(item map[string]types.AttributeValue, k string) int64 {
	if v, ok := item[k].(*types.AttributeValueMemberN); ok {
		x, _ := strconv.ParseInt(v.Value, 10, 64)
		return x
	}
	return 0
}

func albumFrom(item map[string]types.AttributeValue) Album {
	return Album{
		AlbumID:     getS(item, "album_id"),
		Title:       getS(item, "title"),
		Description: getS(item, "description"),
		Owner:       getS(item, "owner"),
	}
}

func photoFrom(item map[string]types.AttributeValue) Photo {
	return Photo{
		AlbumID: getS(item, "album_id"),
		PhotoID: getS(item, "photo_id"),
		Seq:     getN(item, "seq"),
		Status:  getS(item, "status"),
		Key:     getS(item, "s3_key"),
	}
}

func (d *Dynamo) PutAlbum(ctx context.Context, a Album) (bool, error) {
	out, err := d.db.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: &d.albums,
		Item: map[string]types.AttributeValue{
			"album_id":    s(a.AlbumID),
			"title":       s(a.Title),
			"description": s(a.Description),
			"owner":       s(a.Owner),
		},
		ReturnValues: types.ReturnValueAllOld,
	})
	if err != nil {
		return false, err
	}
	return len(out.Attributes) == 0, nil
}

func (d *Dynamo) GetAlbum(ctx context.Context, id string) (*Album, error) {
	out, err := d.db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      &d.albums,
		Key:            map[string]types.AttributeValue{"album_id": s(id)},
		ConsistentRead: aws.Bool(true),
	})
	if err != nil || out.Item == nil {
		return nil, err
	}
	a := albumFrom(out.Item)
	return &a, nil
}

// ListAlbums runs a parallel scan (4 segments) and follows
// LastEvaluatedKey on each segment until the table is exhausted.
func (d *Dynamo) ListAlbums(ctx context.Context) ([]Album, error) {
	const segments = 4
	var (
		mu      sync.Mutex
		all     []Album
		firstEr error
		wg      sync.WaitGroup
	)
	for seg := 0; seg < segments; seg++ {
		wg.Add(1)
		go func(seg int32) {
			defer wg.Done()
			p := dynamodb.NewScanPaginator(d.db, &dynamodb.ScanInput{
				TableName:      &d.albums,
				Segment:        aws.Int32(seg),
				TotalSegments:  aws.Int32(segments),
				ConsistentRead: aws.Bool(true),
			})
			var local []Album
			for p.HasMorePages() {
				page, err := p.NextPage(ctx)
				if err != nil {
					mu.Lock()
					if firstEr == nil {
						firstEr = err
					}
					mu.Unlock()
					return
				}
				for _, it := range page.Items {
					local = append(local, albumFrom(it))
				}
			}
			mu.Lock()
			all = append(all, local...)
			mu.Unlock()
		}(int32(seg))
	}
	wg.Wait()
	if firstEr != nil {
		return nil, firstEr
	}
	if all == nil {
		all = []Album{}
	}
	return all, nil
}

// NextSeq uses an atomic ADD on the counter item. DynamoDB serializes
// updates to a single item, so concurrent callers on any instance
// always get distinct, increasing numbers.
// Concurrent calls for the same album are batched (see SeqBatcher).
func (d *Dynamo) NextSeq(ctx context.Context, albumID string) (int64, error) {
	return d.seq.Next(ctx, albumID)
}

// addSeq atomically adds k to the album's counter and returns the new value.
func (d *Dynamo) addSeq(ctx context.Context, albumID string, k int64) (int64, error) {
	out, err := d.db.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &d.counters,
		Key:                       map[string]types.AttributeValue{"album_id": s(albumID)},
		UpdateExpression:          aws.String("ADD seq :k"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":k": n(k)},
		ReturnValues:              types.ReturnValueUpdatedNew,
	})
	if err != nil {
		return 0, err
	}
	return getN(out.Attributes, "seq"), nil
}

func (d *Dynamo) PutPhoto(ctx context.Context, p Photo) error {
	item := map[string]types.AttributeValue{
		"album_id": s(p.AlbumID),
		"photo_id": s(p.PhotoID),
		"seq":      n(p.Seq),
		"status":   s(p.Status),
	}
	if p.Key != "" {
		item["s3_key"] = s(p.Key)
	}
	_, err := d.db.PutItem(ctx, &dynamodb.PutItemInput{TableName: &d.photos, Item: item})
	return err
}

func (d *Dynamo) GetPhoto(ctx context.Context, albumID, photoID string) (*Photo, error) {
	out, err := d.db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      &d.photos,
		Key:            map[string]types.AttributeValue{"photo_id": s(photoID)},
		ConsistentRead: aws.Bool(true),
	})
	if err != nil || out.Item == nil {
		return nil, err
	}
	p := photoFrom(out.Item)
	if p.AlbumID != albumID { // photo exists but in another album
		return nil, nil
	}
	return &p, nil
}

// FinishPhoto only succeeds if the record still exists and is still
// processing. If a DELETE won the race, the condition fails and we
// return ErrGone so the worker can remove the file it just uploaded.
func (d *Dynamo) FinishPhoto(ctx context.Context, albumID, photoID, status, key string) error {
	expr := "SET #st = :st"
	vals := map[string]types.AttributeValue{":st": s(status), ":proc": s(StatusProcessing), ":a": s(albumID)}
	if key != "" {
		expr += ", s3_key = :k"
		vals[":k"] = s(key)
	}
	_, err := d.db.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &d.photos,
		Key:                       map[string]types.AttributeValue{"photo_id": s(photoID)},
		UpdateExpression:          aws.String(expr),
		ConditionExpression:       aws.String("attribute_exists(photo_id) AND #st = :proc AND album_id = :a"),
		ExpressionAttributeNames:  map[string]string{"#st": "status"},
		ExpressionAttributeValues: vals,
	})
	var ccf *types.ConditionalCheckFailedException
	if errors.As(err, &ccf) {
		return ErrGone
	}
	return err
}

func (d *Dynamo) DeletePhoto(ctx context.Context, albumID, photoID string) (*Photo, error) {
	out, err := d.db.DeleteItem(ctx, &dynamodb.DeleteItemInput{
		TableName: &d.photos,
		Key:       map[string]types.AttributeValue{"photo_id": s(photoID)},
		// Only delete if it belongs to this album; otherwise act as "not found".
		ConditionExpression:       aws.String("album_id = :a"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":a": s(albumID)},
		ReturnValues:              types.ReturnValueAllOld,
	})
	var ccf *types.ConditionalCheckFailedException
	if errors.As(err, &ccf) {
		return nil, nil
	}
	if err != nil || len(out.Attributes) == 0 {
		return nil, err
	}
	p := photoFrom(out.Attributes)
	return &p, nil
}
