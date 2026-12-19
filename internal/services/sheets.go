package services

import (
	"context"
	"fmt"
	"net/url"
)

func (d *Dispatcher) sheetsMetadata(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "spreadsheet_id")
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	if ranges, ok := args["ranges"].([]any); ok && len(ranges) > 0 {
		for _, value := range ranges {
			if text, ok := value.(string); ok {
				query.Add("ranges", text)
			}
		}
	}
	if boolArg(args, "full", false) {
		query.Set("includeGridData", "true")
	}
	return d.getAt(ctx, "https://sheets.googleapis.com", "/v4/spreadsheets/"+id, query)
}

func (d *Dispatcher) sheetsRead(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "spreadsheet_id")
	if err != nil {
		return nil, err
	}
	rangeName := stringArg(args, "range_", stringArg(args, "range", ""))
	if rangeName == "" {
		return nil, fmt.Errorf("range_ is required")
	}
	query := url.Values{}
	queryString(query, "majorDimension", stringArg(args, "major_dimension", "ROWS"))
	return d.getAt(ctx, "https://sheets.googleapis.com", "/v4/spreadsheets/"+id+"/values/"+url.PathEscape(rangeName), query)
}

func (d *Dispatcher) sheetsConditionalFormats(ctx context.Context, args map[string]any) (any, error) {
	id, err := escapedID(args, "spreadsheet_id")
	if err != nil {
		return nil, err
	}
	return d.getAt(ctx, "https://sheets.googleapis.com", "/v4/spreadsheets/"+id, url.Values{"includeGridData": {"true"}})
}
