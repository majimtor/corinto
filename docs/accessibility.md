# Accessibility

The panel targets WCAG 2.2 at level AA (PLAN.md section 16). This document
says what checks that on every change, what was reviewed by hand and
listened to with a screen reader, and on which day, and what does not
conform or was not checked. It is about the
pages of the panel. The page the short links answer when there is no link
has its own rules in `contract/redirect.md`, and was not part of this
review.

## What is checked on every change

Each of these runs in CI, and a change that breaks one does not merge.

- **axe in a browser**, on each of the fourteen pages of the path that
  `e2e/tests/path.spec.js` walks in Chromium and in Spanish, and again on
  six pages at 320 pixels wide. It runs every rule it runs unasked, and the
  rule of the size of a target, its only rule of WCAG 2.2, which is off
  unless asked. By its own statement axe finds on average 57 % of the
  issues a page can have (PLAN.md section 16): what follows is for the
  rest.
- **The contrast of every colour.** The stylesheet names its ten colours in
  one block and uses no other. `TestTheColoursOfTheStylesheetKeepTheirContrast`
  in `internal/panel` computes the contrast of each pair the stylesheet
  puts together and fails under 4.5 to 1 for text and under 3 to 1 for
  what a chart draws and for the edges of a page.
- **The keyboard, the focus, the titles, the language, colour and the
  narrow screen**, in `e2e/tests/access.spec.js`, which is the review
  below turned into a test wherever it could be, and what the pass with
  VoiceOver found and a test can hold.
- **What is wrong with a form**, through the handlers, in
  `TestWhatIsWrongWithAFormIsSaidNextToItsField` and
  `TestWhatIsWrongWithTheFormOfAKeyIsSaidNextToItsField` in
  `internal/panel`: each problem has its text next to its field and in a
  summary that takes the focus, in both languages.
- **Both languages have every text.** A template holds no word of its own,
  and the two catalogues are compared key by key
  (`docs/engineering-rules.md`).

## The review of 2026-11-27

Made on the pages of the panel as the local stack serves them with the
seed, in Chromium 159 at 1280, 390 and 320 pixels wide, with the keyboard
alone where the criterion is about the keyboard, and by reading each page
and its markup. The plan lists what a tool does not see (section 16); the
table follows that list.

| Criterion | What was looked at | Result |
| --- | --- | --- |
| 1.4.1 Use of colour | The two series of a chart differ in their line, solid and dashed, and in their marker, a circle and a square, in the drawing and in its legend. The period that is shown is heavier and has a rule under it. What is wrong with a field is said in words and marked for a screen reader. The state of a link and of a key is a word. A link is underlined | Conforms |
| 1.4.3 Contrast | Text on the page 19.2 to 1; the text that explains, and the labels inside a chart, which are set at 12 pixels, 7.7; a link 6.1; what is wrong with a form 6.4; the text of the two kinds of button 6.1 and 6.4; the text of a notice 17.8 | Conforms |
| 1.4.11 Non-text contrast | The two series against the page, 4.3 and 3.1 to 1; the bar of a breakdown on its track, 3.1; the edges of the page, 3.4; the edge of a field, 7.7; the ring of the focus, 6.1. The lines of the grid of a chart and the lines between the rows of a table are at 1.4 on purpose: no value is read from them alone, since every value of a chart is in its table | Conforms. The second series is close to the limit |
| 1.4.10 Reflow | At 320 pixels no page scrolls sideways. The drawing of a series and the tables of a series and of the status are wider than that: each is inside a region of its own that scrolls, has a name and takes the keyboard | Conforms, by the exception for what needs two dimensions |
| 2.1.1 Keyboard, 2.1.2 No keyboard trap | On the door, the list, the page of a link, the two forms, the keys and the status, the Tab key visits every link, button, field and region once, in the order of the page, and goes on. The table of a series opens with Enter. The first stop of every page skips to its content | Conforms |
| 2.4.2 Page titled | Every title names its page. The page of a link and the status name their period, and the title changes with it. The title of a form that came back wrong begins with "Error:" | Conforms |
| 2.4.7 Focus visible, 2.4.11 Focus not obscured | Every stop of the keyboard shows a ring three pixels wide. No part of a page stays in place over the rest, so nothing covers what has the focus | Conforms |
| 2.5.8 Target size | The rule of axe on every page. Links that stand alone in a bar or in a row are 24 pixels high by their padding; the boxes of a form are 24 pixels a side | Conforms |
| 3.1.1 Language of page, 3.1.2 Language of parts | A page says the language its address names. The link to the other language is written in that language and marked as such | Conforms |
| 3.3.1 Error identification, 3.3.3 Error suggestion | What is wrong with a form is a sentence that says what to do, next to its field and described by it, and in a summary at the top that leads to the field | Conforms |

## The session with a screen reader

On 2026-11-30 the maintainer reported a session with VoiceOver in Safari
26.1, on macOS 26.1, on the panel as the local stack serves it with the
seed, in Spanish. It went through the seven steps below, written
beforehand with what there was to listen for in each, and found nothing
that did not work. It was not exhaustive: the things of the list were not
checked one by one, and something may have been missed.

| Step | What there was to listen for |
| --- | --- |
| The door | The title of the page and the two buttons that enter a workspace, read with a Spanish voice |
| The list of links | The headings and the links in the rotor; the column, said on moving from one cell of the table to another |
| The page of a link | A heading for the name of the link and one for each question; which of the three periods is the one shown; the chart, said as an image with its question and its summary; the table of the series, said as collapsed, and opened |
| A form sent empty | What is wrong, said when the page loads; the link of the summary, which leads to the field; the field, read with its label, its hint and what is wrong with it |
| The keys | Each scope of the form, read with its code, what it lets a key do and whether it is chosen; the key that was issued, with the notice to copy it and its field said as one that cannot be edited; the link that revokes, named with the key it revokes |
| The status | The caption of the table, its headers on moving through it, and the row of the totals |
| Leaving | The button that ends the session |

It is one session, by a person who knows the panel and does not depend on
a screen reader. It says that the pages could be gone through with one. It
does not say that each thing of the list is said as it should be, nor how
the pages serve somebody who uses a screen reader every day.

## The pass that wrote down what VoiceOver says

On 2026-12-02 a script went through the same seven steps with VoiceOver
itself, in Spanish, in Safari 26.1 on macOS 26.1, against the local stack
with the seed. It moved the VoiceOver cursor from each element to the
next, wrote down what VoiceOver said of each, and pressed every link and
button with it. It drives VoiceOver through its scripting interface and is
not in this repository, so the pass is a record and not a check that runs
again. One thing was not done through VoiceOver: the name of a key was
set in its field by the script.

| What | What VoiceOver says of it |
| --- | --- |
| Every page | The link that skips to the content, first; the banner, the navigation of the session under its name, the main part and the footer; each heading with its level |
| A table | Its caption as its name, with how many columns and rows it has; in each cell, the header of its column and its place. The row of the totals of the status is read as one more row |
| The periods | A navigation under its name, with a list of its links, and the one that is shown as the current page, also after another is chosen |
| A chart | An image named by its question and its summary. What opens its table is said to be collapsed, and the table is read once it is pressed |
| A form that comes back wrong | How many problems there are, when the answer loads. The link of each leads to its field, which is read with its label, its hint and what is wrong with it, as required and as invalid |
| The keys | A heading for each key, with what it has; the link that revokes, named with its key; each scope of the form with its code, what it lets a key do and whether it is chosen; the key that was just issued, with the notice to copy it, as a text that is not edited |
| Leaving | The button, and the door after it |

The pass found four things that were wrong. The change that brought this
section fixed them, and they were listened to again.

- A required field was said to be invalid before anything was sent. The
  browser holds a field with `required` as invalid while it is empty, and
  tells a screen reader so. The forms now say that a field is required
  with `aria-required`, and the server refuses an empty one as before.
- After a form came back wrong, VoiceOver began at the top of the page and
  said nothing of what was wrong: an alert that is in a page when it loads
  is not announced. The summary now takes the focus when the answer
  loads, and VoiceOver says how many problems there are.
- Each scope of the form of a key was said with "and 50 more items" after
  its name, which nothing on the page explains. With the box inside its
  label it is not.
- What describes the destination of a link ended at "destinations that
  begin with" and left out where they may begin. Each place is now part
  of the description.

It found three more, which stay as they are.

- **An empty field of date and time is read with a date in it**, the day
  of the pass at half past twelve, by the control of Safari. Whoever
  listens may take the expiry of a link or of a key for set when it is
  not. The label of the field says that it is optional. A text field in
  its place would take the picker of the browser from everybody else.
- A day in a table is read twice, as it is written and in full, because
  it is marked as a date for a program.
- The legend of a chart is read as two labels on their own. The name of
  the image says what the chart shows.

## What does not conform

- **2.2.1 Timing adjustable.** A session ends thirty minutes after its last
  request and twelve hours after it began (PLAN.md section 9). The door
  says so before anyone enters. Nothing warns that the time is about to
  run out, and nothing extends it but another request: a form that is
  sent after it is not taken, and what was typed in it is lost. The panel
  has no script to warn with. In a demo workspace entering again is one
  press and nothing private is behind the session; it has to be solved
  before the panel has accounts.

## What was not checked

- **Any other screen reader.** The session and the pass above were with
  VoiceOver in Safari. The pages were not listened to with NVDA, JAWS or
  TalkBack.
- **The voice.** The record of the pass is text: it does not say whether
  VoiceOver changes its voice for the link to the other language.
- **Text spacing and zoom.** The pages were read at three widths, of which
  320 pixels is what a zoom of 400 % gives a screen 1280 wide. They were
  not read with the spacing of text overridden (1.4.12), or with a zoom
  that enlarges text alone.
- **Forced colours and a dark scheme.** The panel has one colour scheme,
  light. It was not read in the high-contrast mode of an operating system.
- **The field of date and time** in Firefox. It is the control of the
  browser, and how it behaves with a keyboard and with a screen reader
  differs between engines. It was read in Chromium and listened to in
  Safari.
- **Firefox and WebKit** run the demo entry in the browser tests, and
  nothing else: the review was made in Chromium.
- **People.** No person who depends on an assistive technology has used
  the panel.
