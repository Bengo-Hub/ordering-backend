package googlebusiness

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Business Profile calls beyond reviews (8 December 2026): the location's details with a
// whitelisted update, posts, photos and performance. Shapes follow Google's references read on
// 2026-12-08 (Business Information v1, My Business v4, Business Profile Performance v1).

const performanceBase = "https://businessprofileperformance.googleapis.com/v1"

// locationReadMask is what MarketFlow's presence profile compares.
const locationReadMask = "name,title,profile,regularHours,specialHours,phoneNumbers,websiteUri,categories,serviceItems,openInfo,metadata"

// TimeOfDay is Google's time of day.
type TimeOfDay struct {
	Hours   int `json:"hours,omitempty"`
	Minutes int `json:"minutes,omitempty"`
}

// TimePeriod is one opening period.
type TimePeriod struct {
	OpenDay   string    `json:"openDay"` // MONDAY ... SUNDAY
	OpenTime  TimeOfDay `json:"openTime"`
	CloseDay  string    `json:"closeDay"`
	CloseTime TimeOfDay `json:"closeTime"`
}

// LocationDetails is the part of a Business Information location MarketFlow reads and updates.
type LocationDetails struct {
	Name    string `json:"name"` // locations/{id}
	Title   string `json:"title"`
	Profile *struct {
		Description string `json:"description"`
	} `json:"profile,omitempty"`
	RegularHours *struct {
		Periods []TimePeriod `json:"periods"`
	} `json:"regularHours,omitempty"`
	PhoneNumbers *struct {
		PrimaryPhone     string   `json:"primaryPhone,omitempty"`
		AdditionalPhones []string `json:"additionalPhones,omitempty"`
	} `json:"phoneNumbers,omitempty"`
	WebsiteURI   string `json:"websiteUri,omitempty"`
	SpecialHours *struct {
		Periods []SpecialPeriod `json:"specialHourPeriods"`
	} `json:"specialHours,omitempty"`
	Categories *struct {
		Primary    Category   `json:"primaryCategory"`
		Additional []Category `json:"additionalCategories,omitempty"`
	} `json:"categories,omitempty"`
	ServiceItems []ServiceItem `json:"serviceItems,omitempty"`
	OpenInfo     *struct {
		Status string `json:"status"` // OPEN, CLOSED_PERMANENTLY, CLOSED_TEMPORARILY
	} `json:"openInfo,omitempty"`
	Metadata struct {
		PlaceID              string `json:"placeId,omitempty"`
		MapsURI              string `json:"mapsUri,omitempty"`
		NewReviewURI         string `json:"newReviewUri,omitempty"`
		HasGoogleUpdated     bool   `json:"hasGoogleUpdated,omitempty"`     // Google changed something itself
		HasPendingEdits      bool   `json:"hasPendingEdits,omitempty"`      // an edit is still under review
		CanModifyServiceList bool   `json:"canModifyServiceList,omitempty"` // services may be set
		HasVoiceOfMerchant   bool   `json:"hasVoiceOfMerchant,omitempty"`   // verified and in good standing
	} `json:"metadata"`
}

// SpecialPeriod is the hours of one date that differ from the week's.
type SpecialPeriod struct {
	StartDate GDate      `json:"startDate"`
	OpenTime  *TimeOfDay `json:"openTime,omitempty"`
	EndDate   *GDate     `json:"endDate,omitempty"`
	CloseTime *TimeOfDay `json:"closeTime,omitempty"`
	Closed    bool       `json:"closed,omitempty"`
}

// Category is a business category; ServiceTypes are the services Google already knows for it.
type Category struct {
	Name         string `json:"name"`
	DisplayName  string `json:"displayName,omitempty"`
	ServiceTypes []struct {
		ID          string `json:"serviceTypeId"`
		DisplayName string `json:"displayName"`
	} `json:"serviceTypes,omitempty"`
}

// ServiceItem is one service: structured (Google's own type) or free form.
type ServiceItem struct {
	Price      json.RawMessage    `json:"price,omitempty"`
	Structured *StructuredService `json:"structuredServiceItem,omitempty"`
	FreeForm   *FreeFormService   `json:"freeFormServiceItem,omitempty"`
}

// StructuredService is a service Google already knows for the category.
type StructuredService struct {
	ServiceTypeID string `json:"serviceTypeId"`
	Description   string `json:"description,omitempty"`
}

// FreeFormService is a service in the business's own words.
type FreeFormService struct {
	Category string       `json:"category"`
	Label    ServiceLabel `json:"label"`
}

// ServiceLabel is a free-form service's text.
type ServiceLabel struct {
	DisplayName  string `json:"displayName"`
	Description  string `json:"description,omitempty"`
	LanguageCode string `json:"languageCode,omitempty"`
}

// infoName turns a stored accounts/{a}/locations/{l} into the locations/{l} Business Information
// and Performance expect.
func infoName(location string) string {
	if i := strings.Index(location, "locations/"); i >= 0 {
		return location[i:]
	}
	return location
}

// GetLocationDetails reads the location.
func (c *Client) GetLocationDetails(ctx context.Context, location string) (LocationDetails, error) {
	var out LocationDetails
	u := businessInfoBase + "/" + infoName(location) + "?readMask=" + url.QueryEscape(locationReadMask)
	err := c.doJSON(ctx, http.MethodGet, u, nil, &out)
	return out, err
}

// PatchLocationDetails sends body with the given updateMask and returns the updated location.
func (c *Client) PatchLocationDetails(ctx context.Context, location string, body map[string]any, mask []string) (LocationDetails, error) {
	var out LocationDetails
	u := businessInfoBase + "/" + infoName(location) + "?updateMask=" + url.QueryEscape(strings.Join(mask, ","))
	err := c.doJSON(ctx, http.MethodPatch, u, body, &out)
	return out, err
}

// LocalPost is a Google post as MarketFlow sends and reads it.
type LocalPost struct {
	Name         string          `json:"name,omitempty"` // accounts/*/locations/*/localPosts/*
	LanguageCode string          `json:"languageCode,omitempty"`
	Summary      string          `json:"summary,omitempty"`
	TopicType    string          `json:"topicType"` // STANDARD, EVENT, OFFER
	CallToAction *CallToAction   `json:"callToAction,omitempty"`
	Media        []PostMedia     `json:"media,omitempty"`
	Event        *LocalPostEvent `json:"event,omitempty"`
	Offer        *LocalPostOffer `json:"offer,omitempty"`
	SearchURL    string          `json:"searchUrl,omitempty"`
	State        string          `json:"state,omitempty"`
	CreateTime   string          `json:"createTime,omitempty"`
}

// CallToAction is a post's button. URL is left unset for CALL.
type CallToAction struct {
	ActionType string `json:"actionType"` // BOOK, ORDER, SHOP, LEARN_MORE, SIGN_UP, CALL
	URL        string `json:"url,omitempty"`
}

// PostMedia is a picture on a post: Google reads only sourceUrl.
type PostMedia struct {
	MediaFormat string `json:"mediaFormat,omitempty"`
	SourceURL   string `json:"sourceUrl"`
}

// GDate is Google's calendar date.
type GDate struct {
	Year  int `json:"year"`
	Month int `json:"month"`
	Day   int `json:"day"`
}

// LocalPostEvent is the event (or offer period) of a post.
type LocalPostEvent struct {
	Title    string `json:"title"`
	Schedule struct {
		StartDate GDate      `json:"startDate"`
		StartTime *TimeOfDay `json:"startTime,omitempty"`
		EndDate   GDate      `json:"endDate"`
		EndTime   *TimeOfDay `json:"endTime,omitempty"`
	} `json:"schedule"`
}

// LocalPostOffer is the offer of an OFFER post.
type LocalPostOffer struct {
	CouponCode      string `json:"couponCode,omitempty"`
	RedeemOnlineURL string `json:"redeemOnlineUrl,omitempty"`
	TermsConditions string `json:"termsConditions,omitempty"`
}

// CreatePost publishes a post on the location.
func (c *Client) CreatePost(ctx context.Context, location string, p LocalPost) (LocalPost, error) {
	var out LocalPost
	err := c.doJSON(ctx, http.MethodPost, myBusinessV4Base+"/"+location+"/localPosts", p, &out)
	return out, err
}

// PostPage is one page of posts.
type PostPage struct {
	LocalPosts    []LocalPost `json:"localPosts"`
	NextPageToken string      `json:"nextPageToken"`
}

// ListPosts lists the location's posts, up to 100 a page.
func (c *Client) ListPosts(ctx context.Context, location, pageToken string) (PostPage, error) {
	q := url.Values{}
	q.Set("pageSize", "100")
	if pageToken != "" {
		q.Set("pageToken", pageToken)
	}
	var out PostPage
	err := c.doJSON(ctx, http.MethodGet, myBusinessV4Base+"/"+location+"/localPosts?"+q.Encode(), nil, &out)
	return out, err
}

// DeletePost removes a post. name is the full accounts/*/locations/*/localPosts/* name.
func (c *Client) DeletePost(ctx context.Context, name string) error {
	return c.doJSON(ctx, http.MethodDelete, myBusinessV4Base+"/"+name, nil, nil)
}

// MediaItem is a photo on the location.
type MediaItem struct {
	Name                string `json:"name,omitempty"`
	MediaFormat         string `json:"mediaFormat"`
	SourceURL           string `json:"sourceUrl,omitempty"`
	GoogleURL           string `json:"googleUrl,omitempty"`
	LocationAssociation struct {
		Category string `json:"category"`
	} `json:"locationAssociation"`
	Description string `json:"description,omitempty"`
	CreateTime  string `json:"createTime,omitempty"`
}

// CreatePhoto adds a photo from a public URL (Google fetches it).
func (c *Client) CreatePhoto(ctx context.Context, location, sourceURL, category, description string) (MediaItem, error) {
	in := MediaItem{MediaFormat: "PHOTO", SourceURL: sourceURL, Description: description}
	in.LocationAssociation.Category = category
	var out MediaItem
	err := c.doJSON(ctx, http.MethodPost, myBusinessV4Base+"/"+location+"/media", in, &out)
	return out, err
}

// MediaPage is one page of the location's photos and videos. Total counts every one of them.
type MediaPage struct {
	MediaItems    []MediaItem `json:"mediaItems"`
	Total         int         `json:"totalMediaItemCount"`
	NextPageToken string      `json:"nextPageToken"`
}

// ListPhotos lists the location's media, up to 100 a page.
func (c *Client) ListPhotos(ctx context.Context, location, pageToken string) (MediaPage, error) {
	q := url.Values{}
	q.Set("pageSize", "100")
	if pageToken != "" {
		q.Set("pageToken", pageToken)
	}
	var out MediaPage
	err := c.doJSON(ctx, http.MethodGet, myBusinessV4Base+"/"+location+"/media?"+q.Encode(), nil, &out)
	return out, err
}

// DailyMetrics is the performance answer: per metric, the value for each day (missing days are 0).
type DailyMetrics map[string][]DayValue

// DayValue is one day's count.
type DayValue struct {
	Date  string `json:"date"` // YYYY-MM-DD
	Value int64  `json:"value"`
}

// FetchDailyMetrics reads the metrics for from..to (both days included, location time).
func (c *Client) FetchDailyMetrics(ctx context.Context, location string, metrics []string, from, to time.Time) (DailyMetrics, error) {
	q := url.Values{}
	for _, m := range metrics {
		q.Add("dailyMetrics", m)
	}
	q.Set("dailyRange.startDate.year", strconv.Itoa(from.Year()))
	q.Set("dailyRange.startDate.month", strconv.Itoa(int(from.Month())))
	q.Set("dailyRange.startDate.day", strconv.Itoa(from.Day()))
	q.Set("dailyRange.endDate.year", strconv.Itoa(to.Year()))
	q.Set("dailyRange.endDate.month", strconv.Itoa(int(to.Month())))
	q.Set("dailyRange.endDate.day", strconv.Itoa(to.Day()))
	var raw struct {
		Multi []struct {
			Series []struct {
				DailyMetric string `json:"dailyMetric"`
				TimeSeries  struct {
					DatedValues []struct {
						Date  GDate  `json:"date"`
						Value string `json:"value"` // int64 as text, omitted when 0
					} `json:"datedValues"`
				} `json:"timeSeries"`
			} `json:"dailyMetricTimeSeries"`
		} `json:"multiDailyMetricTimeSeries"`
	}
	u := performanceBase + "/" + infoName(location) + ":fetchMultiDailyMetricsTimeSeries?" + q.Encode()
	if err := c.doJSON(ctx, http.MethodGet, u, nil, &raw); err != nil {
		return nil, err
	}
	out := DailyMetrics{}
	for _, m := range raw.Multi {
		for _, s := range m.Series {
			for _, dv := range s.TimeSeries.DatedValues {
				n, _ := strconv.ParseInt(dv.Value, 10, 64)
				out[s.DailyMetric] = append(out[s.DailyMetric], DayValue{
					Date: fmt.Sprintf("%04d-%02d-%02d", dv.Date.Year, dv.Date.Month, dv.Date.Day), Value: n})
			}
		}
	}
	return out, nil
}

// KeywordCount is one monthly search term. Below is true when Google only says the count is
// under Value (it hides small numbers).
type KeywordCount struct {
	Keyword string `json:"keyword"`
	Value   int64  `json:"value"`
	Below   bool   `json:"below_threshold"`
}

// KeywordPage is one page of monthly search terms.
type KeywordPage struct {
	Keywords      []KeywordCount `json:"keywords"`
	NextPageToken string         `json:"next_page_token"`
}

// FetchSearchKeywords reads the monthly search terms for the months of from..to.
func (c *Client) FetchSearchKeywords(ctx context.Context, location string, from, to time.Time, pageToken string) (KeywordPage, error) {
	q := url.Values{}
	q.Set("monthlyRange.startMonth.year", strconv.Itoa(from.Year()))
	q.Set("monthlyRange.startMonth.month", strconv.Itoa(int(from.Month())))
	q.Set("monthlyRange.endMonth.year", strconv.Itoa(to.Year()))
	q.Set("monthlyRange.endMonth.month", strconv.Itoa(int(to.Month())))
	q.Set("pageSize", "100")
	if pageToken != "" {
		q.Set("pageToken", pageToken)
	}
	var raw struct {
		Counts []struct {
			SearchKeyword string `json:"searchKeyword"`
			InsightsValue struct {
				Value     string `json:"value"`
				Threshold string `json:"threshold"`
			} `json:"insightsValue"`
		} `json:"searchKeywordsCounts"`
		NextPageToken string `json:"nextPageToken"`
	}
	u := performanceBase + "/" + infoName(location) + "/searchkeywords/impressions/monthly?" + q.Encode()
	if err := c.doJSON(ctx, http.MethodGet, u, nil, &raw); err != nil {
		return KeywordPage{}, err
	}
	out := KeywordPage{Keywords: []KeywordCount{}, NextPageToken: raw.NextPageToken}
	for _, k := range raw.Counts {
		kc := KeywordCount{Keyword: k.SearchKeyword}
		if k.InsightsValue.Value != "" {
			kc.Value, _ = strconv.ParseInt(k.InsightsValue.Value, 10, 64)
		} else {
			kc.Value, _ = strconv.ParseInt(k.InsightsValue.Threshold, 10, 64)
			kc.Below = true
		}
		out.Keywords = append(out.Keywords, kc)
	}
	return out, nil
}
