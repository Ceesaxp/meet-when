package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"net/smtp"
	"strings"
	"time"

	"github.com/meet-when/meet-when/internal/config"
	"github.com/meet-when/meet-when/internal/models"
)

// EmailTemplate represents a custom email template with subject and body
type EmailTemplate struct {
	Subject string `json:"subject"`
	Body    string `json:"body"`
}

// EmailTemplateData contains the data available for email template placeholders
type EmailTemplateData struct {
	InviteeName    string
	HostName       string
	MeetingName    string
	MeetingTime    string
	Duration       int
	Location       string
	CancelLink     string
	RescheduleLink string
}

// EmailService handles email sending
type EmailService struct {
	cfg *config.Config
}

// NewEmailService creates a new email service
func NewEmailService(cfg *config.Config) *EmailService {
	return &EmailService{cfg: cfg}
}

// parseEmailTemplate parses a JSON email template string
func parseEmailTemplate(templateJSON string) *EmailTemplate {
	if templateJSON == "" {
		return nil
	}
	var tmpl EmailTemplate
	if err := json.Unmarshal([]byte(templateJSON), &tmpl); err != nil {
		log.Printf("Failed to parse email template: %v", err)
		return nil
	}
	// Only return if at least subject or body is set
	if tmpl.Subject == "" && tmpl.Body == "" {
		return nil
	}
	return &tmpl
}

// renderEmailTemplate replaces placeholders in the template with actual values
func renderEmailTemplate(templateStr string, data *EmailTemplateData) string {
	result := templateStr
	result = strings.ReplaceAll(result, "{{invitee_name}}", data.InviteeName)
	result = strings.ReplaceAll(result, "{{host_name}}", data.HostName)
	result = strings.ReplaceAll(result, "{{meeting_name}}", data.MeetingName)
	result = strings.ReplaceAll(result, "{{meeting_time}}", data.MeetingTime)
	result = strings.ReplaceAll(result, "{{duration}}", fmt.Sprintf("%d", data.Duration))
	result = strings.ReplaceAll(result, "{{location}}", data.Location)
	result = strings.ReplaceAll(result, "{{cancel_link}}", data.CancelLink)
	result = strings.ReplaceAll(result, "{{reschedule_link}}", data.RescheduleLink)
	return result
}

// buildEmailTemplateData creates template data from booking details for invitee emails
func (s *EmailService) buildEmailTemplateData(details *BookingWithDetails, timezone *time.Location) *EmailTemplateData {
	startTime := details.Booking.StartTime.In(timezone)

	location := "To be determined"
	if details.Template.LocationType == models.ConferencingProviderPhone {
		// Format phone location with "Call" prefix
		if details.Template.CustomLocation != "" {
			location = "Call " + details.Template.CustomLocation
		}
	} else if details.Booking.ConferenceLink != "" {
		location = details.Booking.ConferenceLink
	} else if details.Template.CustomLocation != "" {
		location = details.Template.CustomLocation
	}

	return &EmailTemplateData{
		InviteeName:    details.Booking.InviteeName,
		HostName:       details.Host.Name,
		MeetingName:    details.Template.Name,
		MeetingTime:    startTime.Format("Monday, January 2, 2006 at 3:04 PM MST"),
		Duration:       details.Booking.Duration,
		Location:       location,
		CancelLink:     fmt.Sprintf("%s/booking/%s", s.cfg.Server.BaseURL, details.Booking.Token),
		RescheduleLink: fmt.Sprintf("%s/m/%s/%s/%s/reschedule/%s", s.cfg.Server.BaseURL, details.Tenant.Slug, details.Host.Slug, details.Template.Slug, details.Booking.ID),
	}
}

// defaultInviteeConfirmationBody returns the default confirmation email body
func (s *EmailService) defaultInviteeConfirmationBody(data *EmailTemplateData) string {
	return fmt.Sprintf(`Hello %s,

Your meeting has been confirmed!

Meeting: %s
With: %s
When: %s
Duration: %d minutes
Location: %s

Need to make changes?
Cancel: %s

Reschedule this meeting:
%s

Best regards,
Meet When`,
		data.InviteeName,
		data.MeetingName,
		data.HostName,
		data.MeetingTime,
		data.Duration,
		data.Location,
		data.CancelLink,
		data.RescheduleLink,
	)
}

// SendBookingRequested sends notification to host about new booking request
func (s *EmailService) SendBookingRequested(ctx context.Context, details *BookingWithDetails) {
	subject := fmt.Sprintf("New booking request from %s", details.Booking.InviteeName)

	// Format time in host's timezone
	hostLoc, _ := time.LoadLocation(details.Host.Timezone)
	startTime := details.Booking.StartTime.In(hostLoc)

	// Extract agenda if provided
	agendaSection := ""
	if details.Booking.Answers != nil {
		if agenda, ok := details.Booking.Answers["agenda"].(string); ok && agenda != "" {
			agendaSection = fmt.Sprintf("\nAgenda:\n%s\n", agenda)
		}
	}

	body := fmt.Sprintf(`Hello %s,

You have a new booking request:

Meeting: %s
From: %s (%s)
When: %s
Duration: %d minutes
%s
Please log in to approve or reject this request:
%s/dashboard/bookings

Best regards,
Meet When`,
		details.Host.Name,
		details.Template.Name,
		details.Booking.InviteeName,
		details.Booking.InviteeEmail,
		startTime.Format("Monday, January 2, 2006 at 3:04 PM MST"),
		details.Booking.Duration,
		agendaSection,
		s.cfg.Server.BaseURL,
	)

	go func() {
		if err := s.sendEmail(details.Host.Email, subject, body, ""); err != nil {
			log.Printf("Error sending email to host %s: %v", details.Host.Email, err)
		}
	}()
}

// SendBookingConfirmed sends confirmation to both host and invitee
func (s *EmailService) SendBookingConfirmed(ctx context.Context, details *BookingWithDetails) {
	// Send to invitee
	s.sendInviteeConfirmation(ctx, details)

	// Send to host
	s.sendHostConfirmation(ctx, details)
}

func (s *EmailService) sendInviteeConfirmation(ctx context.Context, details *BookingWithDetails) {
	// Format time in invitee's timezone
	inviteeLoc, _ := time.LoadLocation(details.Booking.InviteeTimezone)
	if inviteeLoc == nil {
		inviteeLoc = time.UTC
	}

	// Build template data for custom templates
	templateData := s.buildEmailTemplateData(details, inviteeLoc)

	var subject, body string

	// Check for custom confirmation email template
	customTemplate := parseEmailTemplate(details.Template.ConfirmationEmail)
	if customTemplate != nil {
		// Use custom template
		if customTemplate.Subject != "" {
			subject = renderEmailTemplate(customTemplate.Subject, templateData)
		} else {
			subject = fmt.Sprintf("Confirmed: %s with %s", details.Template.Name, details.Host.Name)
		}
		if customTemplate.Body != "" {
			body = renderEmailTemplate(customTemplate.Body, templateData)
		} else {
			body = s.defaultInviteeConfirmationBody(templateData)
		}
	} else {
		// Use default template
		subject = fmt.Sprintf("Confirmed: %s with %s", details.Template.Name, details.Host.Name)
		body = s.defaultInviteeConfirmationBody(templateData)
	}

	// Generate ICS attachment
	ics := s.generateICS(details)

	go func() {
		if err := s.sendEmail(details.Booking.InviteeEmail, subject, body, ics); err != nil {
			log.Printf("Error sending email to invitee %s: %v", details.Booking.InviteeEmail, err)
		}
	}()
}

func (s *EmailService) sendHostConfirmation(ctx context.Context, details *BookingWithDetails) {
	subject := fmt.Sprintf("Meeting confirmed: %s with %s", details.Template.Name, details.Booking.InviteeName)

	hostLoc, _ := time.LoadLocation(details.Host.Timezone)
	startTime := details.Booking.StartTime.In(hostLoc)

	location := "To be determined"
	if details.Template.LocationType == models.ConferencingProviderPhone {
		if details.Template.CustomLocation != "" {
			location = "Call " + details.Template.CustomLocation
		}
	} else if details.Booking.ConferenceLink != "" {
		location = details.Booking.ConferenceLink
	} else if details.Template.CustomLocation != "" {
		location = details.Template.CustomLocation
	}

	// Extract agenda if provided
	agendaSection := ""
	if details.Booking.Answers != nil {
		if agenda, ok := details.Booking.Answers["agenda"].(string); ok && agenda != "" {
			agendaSection = fmt.Sprintf("\nAgenda:\n%s\n", agenda)
		}
	}

	body := fmt.Sprintf(`Hello %s,

A meeting has been confirmed:

Meeting: %s
With: %s (%s)
When: %s
Duration: %d minutes
Location: %s
%s
View all bookings: %s/dashboard/bookings

Best regards,
Meet When`,
		details.Host.Name,
		details.Template.Name,
		details.Booking.InviteeName,
		details.Booking.InviteeEmail,
		startTime.Format("Monday, January 2, 2006 at 3:04 PM MST"),
		details.Booking.Duration,
		location,
		agendaSection,
		s.cfg.Server.BaseURL,
	)

	go func() {
		if err := s.sendEmail(details.Host.Email, subject, body, ""); err != nil {
			log.Printf("Error sending email to host %s: %v", details.Host.Email, err)
		}
	}()
}

// SendBookingCancelled sends cancellation notice
func (s *EmailService) SendBookingCancelled(ctx context.Context, details *BookingWithDetails) {
	// Determine who cancelled and who to notify
	if details.Booking.CancelledBy == "invitee" {
		s.sendCancellationToHost(ctx, details)
	} else {
		s.sendCancellationToInvitee(ctx, details)
	}
}

func (s *EmailService) sendCancellationToHost(ctx context.Context, details *BookingWithDetails) {
	subject := fmt.Sprintf("Meeting cancelled: %s", details.Template.Name)

	hostLoc, _ := time.LoadLocation(details.Host.Timezone)
	startTime := details.Booking.StartTime.In(hostLoc)

	body := fmt.Sprintf(`Hello %s,

A meeting has been cancelled:

Meeting: %s
With: %s (%s)
Was scheduled for: %s

%s

Best regards,
Meet When`,
		details.Host.Name,
		details.Template.Name,
		details.Booking.InviteeName,
		details.Booking.InviteeEmail,
		startTime.Format("Monday, January 2, 2006 at 3:04 PM MST"),
		formatCancelReason(details.Booking.CancelReason),
	)

	go func() {
		if err := s.sendEmail(details.Host.Email, subject, body, ""); err != nil {
			log.Printf("Error sending email to host %s: %v", details.Host.Email, err)
		}
	}()
}

func (s *EmailService) sendCancellationToInvitee(ctx context.Context, details *BookingWithDetails) {
	subject := fmt.Sprintf("Meeting cancelled: %s", details.Template.Name)

	inviteeLoc, _ := time.LoadLocation(details.Booking.InviteeTimezone)
	if inviteeLoc == nil {
		inviteeLoc = time.UTC
	}
	startTime := details.Booking.StartTime.In(inviteeLoc)

	body := fmt.Sprintf(`Hello %s,

Your meeting has been cancelled:

Meeting: %s
With: %s
Was scheduled for: %s

%s

You can book a new time at:
%s/%s/%s

Best regards,
Meet When`,
		details.Booking.InviteeName,
		details.Template.Name,
		details.Host.Name,
		startTime.Format("Monday, January 2, 2006 at 3:04 PM MST"),
		formatCancelReason(details.Booking.CancelReason),
		s.cfg.Server.BaseURL,
		details.Tenant.Slug,
		details.Host.Slug,
	)

	go func() {
		if err := s.sendEmail(details.Booking.InviteeEmail, subject, body, ""); err != nil {
			log.Printf("Error sending email to invitee %s: %v", details.Booking.InviteeEmail, err)
		}
	}()
}

// SendBookingRejected sends rejection notice to invitee
func (s *EmailService) SendBookingRejected(ctx context.Context, details *BookingWithDetails) {
	subject := fmt.Sprintf("Booking request declined: %s", details.Template.Name)

	inviteeLoc, _ := time.LoadLocation(details.Booking.InviteeTimezone)
	if inviteeLoc == nil {
		inviteeLoc = time.UTC
	}
	startTime := details.Booking.StartTime.In(inviteeLoc)

	body := fmt.Sprintf(`Hello %s,

Unfortunately, your booking request was not approved:

Meeting: %s
With: %s
Requested time: %s

%s

You can try booking a different time at:
%s/%s/%s

Best regards,
Meet When`,
		details.Booking.InviteeName,
		details.Template.Name,
		details.Host.Name,
		startTime.Format("Monday, January 2, 2006 at 3:04 PM MST"),
		formatCancelReason(details.Booking.CancelReason),
		s.cfg.Server.BaseURL,
		details.Tenant.Slug,
		details.Host.Slug,
	)

	go func() {
		if err := s.sendEmail(details.Booking.InviteeEmail, subject, body, ""); err != nil {
			log.Printf("Error sending email to invitee %s: %v", details.Booking.InviteeEmail, err)
		}
	}()
}

// SendBookingRescheduled sends reschedule notification to both host and invitee
func (s *EmailService) SendBookingRescheduled(ctx context.Context, details *BookingWithDetails, oldStartTime time.Time) {
	// Send to invitee
	s.sendInviteeRescheduleNotification(ctx, details, oldStartTime)

	// Send to host
	s.sendHostRescheduleNotification(ctx, details, oldStartTime)
}

func (s *EmailService) sendInviteeRescheduleNotification(ctx context.Context, details *BookingWithDetails, oldStartTime time.Time) {
	subject := fmt.Sprintf("Rescheduled: %s with %s", details.Template.Name, details.Host.Name)

	// Format times in invitee's timezone
	inviteeLoc, _ := time.LoadLocation(details.Booking.InviteeTimezone)
	if inviteeLoc == nil {
		inviteeLoc = time.UTC
	}
	oldTimeFormatted := oldStartTime.In(inviteeLoc).Format("Monday, January 2, 2006 at 3:04 PM MST")
	newTimeFormatted := details.Booking.StartTime.In(inviteeLoc).Format("Monday, January 2, 2006 at 3:04 PM MST")

	location := "To be determined"
	if details.Template.LocationType == models.ConferencingProviderPhone {
		if details.Template.CustomLocation != "" {
			location = "Call " + details.Template.CustomLocation
		}
	} else if details.Booking.ConferenceLink != "" {
		location = details.Booking.ConferenceLink
	} else if details.Template.CustomLocation != "" {
		location = details.Template.CustomLocation
	}

	body := fmt.Sprintf(`Hello %s,

Your meeting has been rescheduled.

Meeting: %s
With: %s

Previous time: %s
New time: %s
Duration: %d minutes
Location: %s

Need to make changes?
Cancel: %s/booking/%s

Reschedule this meeting:
%s/m/%s/%s/%s/reschedule/%s

Best regards,
Meet When`,
		details.Booking.InviteeName,
		details.Template.Name,
		details.Host.Name,
		oldTimeFormatted,
		newTimeFormatted,
		details.Booking.Duration,
		location,
		s.cfg.Server.BaseURL,
		details.Booking.Token,
		s.cfg.Server.BaseURL,
		details.Tenant.Slug,
		details.Host.Slug,
		details.Template.Slug,
		details.Booking.ID,
	)

	// Generate ICS attachment with updated time
	ics := s.generateICS(details)

	go func() {
		if err := s.sendEmail(details.Booking.InviteeEmail, subject, body, ics); err != nil {
			log.Printf("Error sending reschedule email to invitee %s: %v", details.Booking.InviteeEmail, err)
		}
	}()
}

// SendBookingUpdated notifies the invitee (and any additional guests) that the
// host has edited the booking. Time is unchanged — that path is
// SendBookingRescheduled. The summary names the changed fields so the
// recipient knows what to look at.
func (s *EmailService) SendBookingUpdated(ctx context.Context, details *BookingWithDetails, changedFields []string) {
	subject := fmt.Sprintf("Updated: %s with %s", details.Template.Name, details.Host.Name)

	inviteeLoc, _ := time.LoadLocation(details.Booking.InviteeTimezone)
	if inviteeLoc == nil {
		inviteeLoc = time.UTC
	}
	timeFormatted := details.Booking.StartTime.In(inviteeLoc).Format("Monday, January 2, 2006 at 3:04 PM MST")

	location := "To be determined"
	if details.Template.LocationType == models.ConferencingProviderPhone {
		if details.Template.CustomLocation != "" {
			location = "Call " + details.Template.CustomLocation
		}
	} else if details.Booking.ConferenceLink != "" {
		location = details.Booking.ConferenceLink
	} else if details.Template.CustomLocation != "" {
		location = details.Template.CustomLocation
	}

	notes := ""
	if details.Booking.Answers != nil {
		if hn, ok := details.Booking.Answers["host_notes"].(string); ok && hn != "" {
			notes = "\n\nNotes from host:\n" + hn
		}
	}

	changes := "the booking"
	if len(changedFields) > 0 {
		changes = strings.Join(changedFields, ", ")
	}

	body := fmt.Sprintf(`Hello %s,

%s has updated %s for your meeting.

Meeting: %s
With: %s
When: %s
Duration: %d minutes
Location: %s%s

Need to make changes?
Cancel: %s/booking/%s

Reschedule this meeting:
%s/m/%s/%s/%s/reschedule/%s

Best regards,
Meet When`,
		details.Booking.InviteeName,
		details.Host.Name,
		changes,
		details.Template.Name,
		details.Host.Name,
		timeFormatted,
		details.Booking.Duration,
		location,
		notes,
		s.cfg.Server.BaseURL,
		details.Booking.Token,
		s.cfg.Server.BaseURL,
		details.Tenant.Slug,
		details.Host.Slug,
		details.Template.Slug,
		details.Booking.ID,
	)

	ics := s.generateICS(details)

	recipients := append([]string{details.Booking.InviteeEmail}, details.Booking.AdditionalGuests...)
	for _, addr := range recipients {
		addr := addr
		go func() {
			if err := s.sendEmail(addr, subject, body, ics); err != nil {
				log.Printf("Error sending booking-updated email to %s: %v", addr, err)
			}
		}()
	}
}

// defaultReminderBody returns the default reminder email body
func (s *EmailService) defaultReminderBody(data *EmailTemplateData) string {
	return fmt.Sprintf(`Hello %s,

This is a reminder about your upcoming meeting:

Meeting: %s
With: %s
When: %s
Duration: %d minutes
Location: %s

Need to make changes?
Cancel: %s

Reschedule this meeting:
%s

Best regards,
Meet When`,
		data.InviteeName,
		data.MeetingName,
		data.HostName,
		data.MeetingTime,
		data.Duration,
		data.Location,
		data.CancelLink,
		data.RescheduleLink,
	)
}

// SendBookingReminder sends a reminder email to the invitee before their meeting
func (s *EmailService) SendBookingReminder(ctx context.Context, details *BookingWithDetails) {
	// Format time in invitee's timezone
	inviteeLoc, _ := time.LoadLocation(details.Booking.InviteeTimezone)
	if inviteeLoc == nil {
		inviteeLoc = time.UTC
	}

	// Build template data for custom templates
	templateData := s.buildEmailTemplateData(details, inviteeLoc)

	var subject, body string

	// Check for custom reminder email template
	customTemplate := parseEmailTemplate(details.Template.ReminderEmail)
	if customTemplate != nil {
		// Use custom template
		if customTemplate.Subject != "" {
			subject = renderEmailTemplate(customTemplate.Subject, templateData)
		} else {
			subject = fmt.Sprintf("Reminder: %s with %s tomorrow", details.Template.Name, details.Host.Name)
		}
		if customTemplate.Body != "" {
			body = renderEmailTemplate(customTemplate.Body, templateData)
		} else {
			body = s.defaultReminderBody(templateData)
		}
	} else {
		// Use default template
		subject = fmt.Sprintf("Reminder: %s with %s tomorrow", details.Template.Name, details.Host.Name)
		body = s.defaultReminderBody(templateData)
	}

	// Generate ICS attachment
	ics := s.generateICS(details)

	go func() {
		if err := s.sendEmail(details.Booking.InviteeEmail, subject, body, ics); err != nil {
			log.Printf("Error sending reminder email to invitee %s: %v", details.Booking.InviteeEmail, err)
		}
	}()
}

func (s *EmailService) sendHostRescheduleNotification(ctx context.Context, details *BookingWithDetails, oldStartTime time.Time) {
	subject := fmt.Sprintf("Meeting rescheduled: %s with %s", details.Template.Name, details.Booking.InviteeName)

	// Format times in host's timezone
	hostLoc, _ := time.LoadLocation(details.Host.Timezone)
	if hostLoc == nil {
		hostLoc = time.UTC
	}
	oldTimeFormatted := oldStartTime.In(hostLoc).Format("Monday, January 2, 2006 at 3:04 PM MST")
	newTimeFormatted := details.Booking.StartTime.In(hostLoc).Format("Monday, January 2, 2006 at 3:04 PM MST")

	location := "To be determined"
	if details.Template.LocationType == models.ConferencingProviderPhone {
		if details.Template.CustomLocation != "" {
			location = "Call " + details.Template.CustomLocation
		}
	} else if details.Booking.ConferenceLink != "" {
		location = details.Booking.ConferenceLink
	} else if details.Template.CustomLocation != "" {
		location = details.Template.CustomLocation
	}

	body := fmt.Sprintf(`Hello %s,

A meeting has been rescheduled.

Meeting: %s
With: %s (%s)

Previous time: %s
New time: %s
Duration: %d minutes
Location: %s

View all bookings: %s/dashboard/bookings

Best regards,
Meet When`,
		details.Host.Name,
		details.Template.Name,
		details.Booking.InviteeName,
		details.Booking.InviteeEmail,
		oldTimeFormatted,
		newTimeFormatted,
		details.Booking.Duration,
		location,
		s.cfg.Server.BaseURL,
	)

	go func() {
		if err := s.sendEmail(details.Host.Email, subject, body, ""); err != nil {
			log.Printf("Error sending reschedule email to host %s: %v", details.Host.Email, err)
		}
	}()
}

// generateICS creates an ICS calendar attachment
func (s *EmailService) generateICS(details *BookingWithDetails) string {
	location := ""
	if details.Template.LocationType == models.ConferencingProviderPhone {
		if details.Template.CustomLocation != "" {
			location = "Call " + details.Template.CustomLocation
		}
	} else if details.Booking.ConferenceLink != "" {
		location = details.Booking.ConferenceLink
	} else if details.Template.CustomLocation != "" {
		location = details.Template.CustomLocation
	}

	// Build description with template description and agenda if provided
	description := details.Template.Description
	if details.Booking.Answers != nil {
		if agenda, ok := details.Booking.Answers["agenda"].(string); ok && agenda != "" {
			if description != "" {
				description += "\n\n"
			}
			description += "Agenda:\n" + agenda
		}
	}

	// Add reschedule link
	rescheduleURL := fmt.Sprintf("%s/m/%s/%s/%s/reschedule/%s",
		s.cfg.Server.BaseURL, details.Tenant.Slug, details.Host.Slug, details.Template.Slug, details.Booking.ID)
	if description != "" {
		description += "\n\n"
	}
	description += "Reschedule this meeting:\n" + rescheduleURL

	ics := fmt.Sprintf(`BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//MeetWhen//EN
METHOD:REQUEST
BEGIN:VEVENT
UID:%s@meetwhen
DTSTART:%s
DTEND:%s
SUMMARY:%s with %s
DESCRIPTION:%s
LOCATION:%s
ORGANIZER;CN=%s:mailto:%s
ATTENDEE;CN=%s:mailto:%s
STATUS:CONFIRMED
END:VEVENT
END:VCALENDAR`,
		details.Booking.ID,
		details.Booking.StartTime.UTC().Format("20060102T150405Z"),
		details.Booking.EndTime.UTC().Format("20060102T150405Z"),
		details.Template.Name,
		details.Host.Name,
		escapeICS(description),
		escapeICS(location),
		details.Host.Name,
		details.Host.Email,
		details.Booking.InviteeName,
		details.Booking.InviteeEmail,
	)

	return ics
}

// GenerateICS creates an ICS calendar file content for a booking (public wrapper)
func (s *EmailService) GenerateICS(details *BookingWithDetails) string {
	return s.generateICS(details)
}

// sendEmail sends an email (supports both SMTP and Mailgun)
func (s *EmailService) sendEmail(to, subject, body, icsAttachment string) error {
	if s.cfg.Email.Provider == "mailgun" {
		return s.sendMailgun(to, subject, body, icsAttachment)
	}
	return s.sendSMTP(to, subject, body, icsAttachment)
}

func (s *EmailService) sendSMTP(to, subject, body, icsAttachment string) error {
	from := s.cfg.Email.FromAddress
	host := s.cfg.Email.SMTPHost
	port := s.cfg.Email.SMTPPort

	var msg bytes.Buffer

	// Headers
	msg.WriteString(fmt.Sprintf("From: %s <%s>\r\n", s.cfg.Email.FromName, from))
	msg.WriteString(fmt.Sprintf("To: %s\r\n", to))
	msg.WriteString(fmt.Sprintf("Subject: %s\r\n", subject))

	if icsAttachment != "" {
		// Multipart message with attachment
		boundary := "----=_Part_0_123456789"
		msg.WriteString("MIME-Version: 1.0\r\n")
		msg.WriteString(fmt.Sprintf("Content-Type: multipart/mixed; boundary=\"%s\"\r\n", boundary))
		msg.WriteString("\r\n")

		// Text part
		msg.WriteString(fmt.Sprintf("--%s\r\n", boundary))
		msg.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
		msg.WriteString("\r\n")
		msg.WriteString(body)
		msg.WriteString("\r\n")

		// ICS attachment
		msg.WriteString(fmt.Sprintf("--%s\r\n", boundary))
		msg.WriteString("Content-Type: text/calendar; charset=utf-8; method=REQUEST\r\n")
		msg.WriteString("Content-Disposition: attachment; filename=\"invite.ics\"\r\n")
		msg.WriteString("\r\n")
		msg.WriteString(icsAttachment)
		msg.WriteString("\r\n")

		msg.WriteString(fmt.Sprintf("--%s--\r\n", boundary))
	} else {
		msg.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
		msg.WriteString("\r\n")
		msg.WriteString(body)
	}

	addr := fmt.Sprintf("%s:%d", host, port)

	var auth smtp.Auth
	if s.cfg.Email.SMTPUser != "" {
		auth = smtp.PlainAuth("", s.cfg.Email.SMTPUser, s.cfg.Email.SMTPPassword, host)
	}

	return smtp.SendMail(addr, auth, from, []string{to}, msg.Bytes())
}

func (s *EmailService) sendMailgun(to, subject, body, icsAttachment string) error {
	// Mailgun API implementation
	// For MVP, we'll use the SMTP relay which is simpler
	return s.sendSMTP(to, subject, body, icsAttachment)
}

// SendConferencingFailed notifies the host that creating a conference link
// (e.g. a Zoom meeting) failed for a booking — typically because the OAuth
// token has expired or been revoked. The booking still confirms; the host
// needs to reconnect (and may use the booking edit flow to regenerate the
// link once reconnected).
func (s *EmailService) SendConferencingFailed(ctx context.Context, host *models.Host, provider, reason, errMsg string) {
	subject := fmt.Sprintf("Action needed: %s link could not be created", provider)

	reconnectHint := ""
	if reason == "reauth_required" {
		reconnectHint = fmt.Sprintf("Your %s connection appears to have expired. Reconnect here:\n%s/dashboard/calendars\n\n", provider, s.cfg.Server.BaseURL)
	}

	body := fmt.Sprintf(`Hello %s,

We could not generate a %s meeting link for a recent booking on your calendar.

%sReason: %s

The booking is still confirmed — the invitee has been notified — but no conference link was attached. After reconnecting %s, you can edit the booking from your dashboard to regenerate the link, which will send an updated invitation to the attendees.

Best regards,
Meet When`,
		host.Name,
		provider,
		reconnectHint,
		errMsg,
		provider,
	)

	go func() {
		if err := s.sendEmail(host.Email, subject, body, ""); err != nil {
			log.Printf("[EMAIL] Error sending conferencing failure notification to %s: %v", host.Email, err)
		}
	}()
}

// SendCalendarSyncFailed notifies the host that their calendar sync has failed
func (s *EmailService) SendCalendarSyncFailed(ctx context.Context, host *models.Host, calendarName, errMsg string) {
	subject := fmt.Sprintf("Calendar sync failed: %s", calendarName)

	body := fmt.Sprintf(`Hello %s,

Your calendar "%s" has stopped syncing. This usually means the connection has expired and needs to be reconnected.

Error: %s

Please reconnect your calendar:
%s/dashboard/calendars

Until reconnected, new bookings will not appear on your calendar automatically. You can use the "Retry Calendar Sync" button on each booking to add them manually after reconnecting.

Best regards,
Meet When`,
		host.Name,
		calendarName,
		errMsg,
		s.cfg.Server.BaseURL,
	)

	go func() {
		if err := s.sendEmail(host.Email, subject, body, ""); err != nil {
			log.Printf("[EMAIL] Error sending calendar sync failure notification to %s: %v", host.Email, err)
		}
	}()
}

// SendCalendarAccessNotGranted tells the host that their Google grant does
// not let MeetWhen read their calendars.
func (s *EmailService) SendCalendarAccessNotGranted(ctx context.Context, host *models.Host, calendarName string) {
	subject, body := calendarAccessNotGrantedEmail(s.cfg, host, calendarName)

	go func() {
		if err := s.sendEmail(host.Email, subject, body, ""); err != nil {
			log.Printf("[EMAIL] Error sending calendar access notification to %s: %v", host.Email, err)
		}
	}()
}

// calendarAccessNotGrantedEmail builds the subject and plain-text body of
// the access-not-granted email.
func calendarAccessNotGrantedEmail(cfg *config.Config, host *models.Host, calendarName string) (subject, body string) {
	account := "your Google Calendar"
	if calendarName != "" && calendarName != "Google Calendar" {
		account = fmt.Sprintf("your Google Calendar (%s)", calendarName)
	}

	subject = "Action needed: let MeetWhen see your Google Calendar"
	body = fmt.Sprintf(`Hello %s,

When you connected %s, Google gave MeetWhen permission to add events but not to see your calendars. So MeetWhen can't check when you're busy, and your booking page may offer times that clash with your existing events.

To fix it:
1. Open %s/dashboard/calendars
2. Click "Reconnect Google Calendar"
3. On Google's consent screen, leave every permission ticked

Sorry about this. We should have caught it when you connected.

Best regards,
Meet When`,
		host.Name,
		account,
		cfg.Server.BaseURL,
	)
	return subject, body
}

func formatCancelReason(reason string) string {
	if reason == "" {
		return ""
	}
	return fmt.Sprintf("Reason: %s", reason)
}

// hostedEventTime returns the start time formatted in the event's timezone
// (which is the host's perspective at scheduling time). Hosted-event attendees
// don't carry a per-attendee tz today, so this is the best display choice.
func hostedEventTime(event *models.HostedEvent) string {
	loc, err := time.LoadLocation(event.Timezone)
	if err != nil || loc == nil {
		loc = time.UTC
	}
	return event.StartTime.In(loc).Format("Monday, January 2, 2006 at 3:04 PM MST")
}

// hostedEventLocationLabel returns the human-readable location for an event
// (mirrors the per-LocationType branching in booking emails).
func hostedEventLocationLabel(event *models.HostedEvent) string {
	switch event.LocationType {
	case models.ConferencingProviderPhone:
		if event.CustomLocation != "" {
			return "Call " + event.CustomLocation
		}
	case models.ConferencingProviderCustom:
		if event.CustomLocation != "" {
			return event.CustomLocation
		}
	}
	if event.ConferenceLink != "" {
		return event.ConferenceLink
	}
	if event.CustomLocation != "" {
		return event.CustomLocation
	}
	return "To be determined"
}

// SendHostedEventInvited sends an invitation to a single attendee. Used both
// at create time (every attendee) and on update when an attendee is added.
func (s *EmailService) SendHostedEventInvited(ctx context.Context, event *models.HostedEvent, attendee *models.HostedEventAttendee, host *models.Host, tenant *models.Tenant) {
	if attendee == nil || attendee.Email == "" {
		return
	}
	subject := fmt.Sprintf("%s invited you: %s", host.Name, event.Title)

	greeting := "Hello"
	if attendee.Name != "" {
		greeting = "Hello " + attendee.Name
	}

	descriptionBlock := ""
	if event.Description != "" {
		descriptionBlock = fmt.Sprintf("\n%s\n", event.Description)
	}

	body := fmt.Sprintf(`%s,

%s has scheduled a meeting with you:

Meeting: %s
When: %s
Duration: %d minutes
Location: %s
%s
This event has been added to your calendar. RSVP via your calendar app.

Best regards,
Meet When`,
		greeting,
		host.Name,
		event.Title,
		hostedEventTime(event),
		event.Duration,
		hostedEventLocationLabel(event),
		descriptionBlock,
	)

	ics := s.generateICSForHostedEvent(event, host, attendee, "REQUEST", "CONFIRMED")

	go func() {
		if err := s.sendEmail(attendee.Email, subject, body, ics); err != nil {
			log.Printf("[EMAIL] Error sending hosted-event invitation to %s: %v", attendee.Email, err)
		}
	}()

	// Notify the host as well, but only for create-time invitations the host
	// will have a list of all attendees in their calendar — skip a per-host
	// duplicate to avoid noise. (Mirrors booking flow which sends one host
	// email per booking, not per guest.)
	_ = tenant
}

// SendHostedEventUpdated notifies a retained attendee that material event
// fields changed (time, title, location, etc.).
func (s *EmailService) SendHostedEventUpdated(ctx context.Context, event *models.HostedEvent, attendee *models.HostedEventAttendee, host *models.Host, tenant *models.Tenant, changedFields []string) {
	if attendee == nil || attendee.Email == "" {
		return
	}
	subject := fmt.Sprintf("Updated: %s", event.Title)

	greeting := "Hello"
	if attendee.Name != "" {
		greeting = "Hello " + attendee.Name
	}

	changedSummary := ""
	if len(changedFields) > 0 {
		changedSummary = fmt.Sprintf("\nWhat changed: %s\n", strings.Join(changedFields, ", "))
	}

	body := fmt.Sprintf(`%s,

%s updated a meeting with you:

Meeting: %s
When: %s
Duration: %d minutes
Location: %s
%s
Your calendar has been updated automatically.

Best regards,
Meet When`,
		greeting,
		host.Name,
		event.Title,
		hostedEventTime(event),
		event.Duration,
		hostedEventLocationLabel(event),
		changedSummary,
	)

	ics := s.generateICSForHostedEvent(event, host, attendee, "REQUEST", "CONFIRMED")

	go func() {
		if err := s.sendEmail(attendee.Email, subject, body, ics); err != nil {
			log.Printf("[EMAIL] Error sending hosted-event update to %s: %v", attendee.Email, err)
		}
	}()

	_ = tenant
}

// SendHostedEventUpdatedToHost notifies the host (organizer) that their own
// event changed. Mirrors the per-host reschedule notification in the booking
// flow: the host was missing from the update fan-out, so they never learned
// their own edits took effect. The attached ICS also refreshes the host's
// calendar copy.
func (s *EmailService) SendHostedEventUpdatedToHost(ctx context.Context, event *models.HostedEvent, host *models.Host, tenant *models.Tenant, attendees []*models.HostedEventAttendee, changedFields []string) {
	if host == nil || host.Email == "" {
		return
	}
	subject := fmt.Sprintf("Updated: %s", event.Title)

	changedSummary := ""
	if len(changedFields) > 0 {
		changedSummary = fmt.Sprintf("\nWhat changed: %s\n", strings.Join(changedFields, ", "))
	}

	attendeeList := "None"
	if len(attendees) > 0 {
		names := make([]string, 0, len(attendees))
		for _, a := range attendees {
			if a.Name != "" {
				names = append(names, fmt.Sprintf("%s <%s>", a.Name, a.Email))
			} else {
				names = append(names, a.Email)
			}
		}
		attendeeList = strings.Join(names, ", ")
	}

	body := fmt.Sprintf(`Hello %s,

Your event has been updated:

Meeting: %s
When: %s
Duration: %d minutes
Location: %s
Attendees: %s
%s
Your attendees have been notified and your calendar has been updated.

Best regards,
Meet When`,
		host.Name,
		event.Title,
		hostedEventTime(event),
		event.Duration,
		hostedEventLocationLabel(event),
		attendeeList,
		changedSummary,
	)

	// Build the ICS with the host as the calendar party so their own client
	// updates the event in place.
	hostParty := &models.HostedEventAttendee{Email: host.Email, Name: host.Name}
	ics := s.generateICSForHostedEvent(event, host, hostParty, "REQUEST", "CONFIRMED")

	go func() {
		if err := s.sendEmail(host.Email, subject, body, ics); err != nil {
			log.Printf("[EMAIL] Error sending hosted-event update to host %s: %v", host.Email, err)
		}
	}()

	_ = tenant
}

// SendHostedEventCancelled notifies an attendee that the entire event was
// cancelled. The ICS is METHOD:CANCEL so calendar clients can remove it.
func (s *EmailService) SendHostedEventCancelled(ctx context.Context, event *models.HostedEvent, attendee *models.HostedEventAttendee, host *models.Host, tenant *models.Tenant) {
	if attendee == nil || attendee.Email == "" {
		return
	}
	subject := fmt.Sprintf("Cancelled: %s", event.Title)

	greeting := "Hello"
	if attendee.Name != "" {
		greeting = "Hello " + attendee.Name
	}

	body := fmt.Sprintf(`%s,

%s has cancelled this meeting:

Meeting: %s
Was scheduled for: %s

%s

The event has been removed from your calendar.

Best regards,
Meet When`,
		greeting,
		host.Name,
		event.Title,
		hostedEventTime(event),
		formatCancelReason(event.CancelReason),
	)

	ics := s.generateICSForHostedEvent(event, host, attendee, "CANCEL", "CANCELLED")

	go func() {
		if err := s.sendEmail(attendee.Email, subject, body, ics); err != nil {
			log.Printf("[EMAIL] Error sending hosted-event cancellation to %s: %v", attendee.Email, err)
		}
	}()

	_ = tenant
}

// SendHostedEventCancelledToHost confirms to the host (organizer) that their
// own event was cancelled. Mirrors SendHostedEventUpdatedToHost; the attached
// CANCEL ICS also removes the event from the host's own calendar client.
func (s *EmailService) SendHostedEventCancelledToHost(ctx context.Context, event *models.HostedEvent, host *models.Host, tenant *models.Tenant, attendees []*models.HostedEventAttendee) {
	if host == nil || host.Email == "" {
		return
	}
	subject := fmt.Sprintf("Cancelled: %s", event.Title)

	attendeeList := "None"
	if len(attendees) > 0 {
		names := make([]string, 0, len(attendees))
		for _, a := range attendees {
			if a.Name != "" {
				names = append(names, fmt.Sprintf("%s <%s>", a.Name, a.Email))
			} else {
				names = append(names, a.Email)
			}
		}
		attendeeList = strings.Join(names, ", ")
	}

	body := fmt.Sprintf(`Hello %s,

Your event has been cancelled:

Meeting: %s
Was scheduled for: %s
Attendees: %s

%s

Your attendees have been notified and the event has been removed from your calendar.

Best regards,
Meet When`,
		host.Name,
		event.Title,
		hostedEventTime(event),
		attendeeList,
		formatCancelReason(event.CancelReason),
	)

	// CANCEL ICS with the host as the calendar party so their own client
	// removes the event.
	hostParty := &models.HostedEventAttendee{Email: host.Email, Name: host.Name}
	ics := s.generateICSForHostedEvent(event, host, hostParty, "CANCEL", "CANCELLED")

	go func() {
		if err := s.sendEmail(host.Email, subject, body, ics); err != nil {
			log.Printf("[EMAIL] Error sending hosted-event cancellation to host %s: %v", host.Email, err)
		}
	}()

	_ = tenant
}

// SendHostedEventCancelledForAttendee notifies an attendee that they were
// removed from an event that otherwise still goes ahead.
func (s *EmailService) SendHostedEventCancelledForAttendee(ctx context.Context, event *models.HostedEvent, attendee *models.HostedEventAttendee, host *models.Host, tenant *models.Tenant) {
	if attendee == nil || attendee.Email == "" {
		return
	}
	subject := fmt.Sprintf("You were removed from: %s", event.Title)

	greeting := "Hello"
	if attendee.Name != "" {
		greeting = "Hello " + attendee.Name
	}

	body := fmt.Sprintf(`%s,

%s has removed you from this meeting:

Meeting: %s
Was scheduled for: %s

The event has been removed from your calendar.

Best regards,
Meet When`,
		greeting,
		host.Name,
		event.Title,
		hostedEventTime(event),
	)

	// CANCEL ICS scoped to this attendee — removes only their copy.
	ics := s.generateICSForHostedEvent(event, host, attendee, "CANCEL", "CANCELLED")

	go func() {
		if err := s.sendEmail(attendee.Email, subject, body, ics); err != nil {
			log.Printf("[EMAIL] Error sending hosted-event removal to %s: %v", attendee.Email, err)
		}
	}()

	_ = tenant
}

// SendHostedEventReminder sends a 24-hour reminder to a single attendee.
func (s *EmailService) SendHostedEventReminder(ctx context.Context, event *models.HostedEvent, attendee *models.HostedEventAttendee, host *models.Host, tenant *models.Tenant) {
	if attendee == nil || attendee.Email == "" {
		return
	}
	subject := fmt.Sprintf("Reminder: %s tomorrow", event.Title)

	greeting := "Hello"
	if attendee.Name != "" {
		greeting = "Hello " + attendee.Name
	}

	body := fmt.Sprintf(`%s,

This is a reminder of your upcoming meeting with %s:

Meeting: %s
When: %s
Duration: %d minutes
Location: %s

See you tomorrow.

Best regards,
Meet When`,
		greeting,
		host.Name,
		event.Title,
		hostedEventTime(event),
		event.Duration,
		hostedEventLocationLabel(event),
	)

	go func() {
		if err := s.sendEmail(attendee.Email, subject, body, ""); err != nil {
			log.Printf("[EMAIL] Error sending hosted-event reminder to %s: %v", attendee.Email, err)
		}
	}()

	_ = tenant
}

// generateICSForHostedEvent emits an ICS payload for a hosted event addressed
// to a single attendee. method is "REQUEST" for invites/updates or "CANCEL"
// for cancellations; status is "CONFIRMED" or "CANCELLED" accordingly.
func (s *EmailService) generateICSForHostedEvent(event *models.HostedEvent, host *models.Host, attendee *models.HostedEventAttendee, method, status string) string {
	location := ""
	switch event.LocationType {
	case models.ConferencingProviderPhone:
		if event.CustomLocation != "" {
			location = "Call " + event.CustomLocation
		}
	default:
		if event.ConferenceLink != "" {
			location = event.ConferenceLink
		} else if event.CustomLocation != "" {
			location = event.CustomLocation
		}
	}

	attendeeName := attendee.Name
	if attendeeName == "" {
		attendeeName = attendee.Email
	}

	return fmt.Sprintf(`BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//MeetWhen//EN
METHOD:%s
BEGIN:VEVENT
UID:%s@meetwhen
DTSTART:%s
DTEND:%s
SUMMARY:%s
DESCRIPTION:%s
LOCATION:%s
ORGANIZER;CN=%s:mailto:%s
ATTENDEE;CN=%s:mailto:%s
STATUS:%s
END:VEVENT
END:VCALENDAR`,
		method,
		event.ID,
		event.StartTime.UTC().Format("20060102T150405Z"),
		event.EndTime.UTC().Format("20060102T150405Z"),
		escapeICS(event.Title),
		escapeICS(event.Description),
		escapeICS(location),
		host.Name,
		host.Email,
		attendeeName,
		attendee.Email,
		status,
	)
}

func escapeICS(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, ";", "\\;")
	s = strings.ReplaceAll(s, ",", "\\,")
	s = strings.ReplaceAll(s, "\n", "\\n")
	return s
}

// HTMLEmail represents an HTML email template
type HTMLEmail struct {
	Subject string
	Body    template.HTML
}

// RenderHTMLEmail renders an HTML email template
func (s *EmailService) RenderHTMLEmail(templateName string, data interface{}) (*HTMLEmail, error) {
	// For MVP, we use plain text emails
	// HTML email templates can be added later
	return nil, nil
}
