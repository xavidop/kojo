package datadog

// This file holds what the adapter assumes about Datadog that its
// documentation (the Webhooks integration, Error Tracking monitors, monitor
// notification variables, the v1 and v2 OpenAPI descriptions, the sites
// page; read 2026-12-04) does not settle. None of it has run against a live
// Datadog organization: the tests use fakes built from those documents.
// When something fails against Datadog, look here first.
//
//  1. $ALERT_SCOPE of a multi alert Error Tracking monitor grouped by
//     issue.id, service and env is those tags as key:value pairs separated
//     by commas, such as "issue.id:c1726a66-…, service:checkout, env:prod".
//     The webhooks page documents the variable as a "comma-separated list
//     of tags triggering the alert" with the example
//     "availability-zone:us-east-1a, role:computing-node", and the monitor
//     page does not show it for Error Tracking. scopeTags takes spaces after
//     commas, values that hold colons, and keys with or without a leading @.
//  2. A custom header whose value names a custom variable hidden from view,
//     {"X-Kojo-Webhook-Secret": "$KOJO_WEBHOOK_SECRET"}, arrives with the
//     variable's value in it. The page says custom variables may be used in
//     custom headers and may be hidden; it shows no example of both.
//  3. $ID, "ID of the event", is the same when Datadog retries a
//     notification and differs between notifications, so it tells a
//     repeated delivery from a new one.
//  4. An Error Tracking monitor's notification has $EVENT_TYPE
//     error_tracking_alert (the page's table of event types) and an
//     $ALERT_TRANSITION of Triggered or Re-Triggered when it fires (the
//     page's examples: Recovered, Triggered / Re-Triggered, No Data /
//     Re-No Data, Warn / Re-Warn, Renotify).
//  5. Datadog documents no address of an issue's page, only {{issue.link}}
//     in a monitor's message, which a payload of $VARIABLES cannot carry. An
//     alert links the monitor instead, https://<web app>/monitors/<id>, with
//     the web app's address of each site from the sites page.
//  6. A frame's git_file_location.first_line is the frame's own line, and
//     the line code_snippet.offset numbers is code_snippet.lines[0] (the
//     schema: "Line number of the first line of the snippet, starting at
//     1"), so the frame's line is lines[first_line-offset].
//  7. error_stack.frames are "from the top of the stack": the first one is
//     the frame that raised. framesOf reverses them, because alerts.Exception
//     keeps frames oldest first, as Sentry sends them.
//  8. An issue's service attribute is spelled as the service tag of the
//     monitor's group, compared without case.
//  9. POST /api/v2/error-tracking/issues/search, which needs
//     error_tracking_read, answers 403 to an application key without it, as
//     GET of an issue documents it does. Check uses a search of the last
//     minute for a service named kojo-doctor-probe: it changes nothing and
//     finds nothing.
// 10. A monitor groups by several attributes as .by("issue.id,service,env").
//     The v1 Monitor API's description of an Error Tracking query says
//     "`group by` Comma-separated list of attributes to group by - should
//     contain at least `issue.id`", in the template
//     error-tracking(query).source(issue_source).new().rollup(rollup_method[,
//     measure]).by(group_by).last(time_window) operator #. Every Error
//     Tracking example (the monitor page, the API clients'
//     CreateMonitor_440013737) groups by issue.id alone; the API clients'
//     ci-pipelines example (CreateMonitor_3790803616) writes two groups as
//     .by("@git.branch,@ci.pipeline.name"). The docs and kojo setup datadog
//     therefore set the groups in the monitor editor and give the query as
//     an example to check.
