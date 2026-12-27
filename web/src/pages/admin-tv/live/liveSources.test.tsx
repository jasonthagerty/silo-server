// @vitest-environment jsdom
import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { v2Problem } from "@/api/v2/problems.test-support";
import { v2 } from "@/api/v2/request";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { TEST_AUTHORITY } from "../adminTv.test-support";
import {
  calls,
  channel,
  GET_SOURCE,
  guideSource,
  job,
  open,
  page,
  serve,
  source,
} from "./liveAdmin.test-support";

vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn() } }));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => TEST_AUTHORITY,
  isCapturedProfileAuthorityActive: () => true,
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: { id: 1 } }) }));
vi.mock("@/hooks/queries/admin/users", () => ({
  useAdminUsers: () => ({ data: [{ id: 5, username: "sam" }] }),
}));

beforeEach(() => {
  stubRadixDom();
  vi.mocked(v2).mockReset();
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

const CHECK = "POST /api/v2/admin/tv/sources/tuner/guide";
const OWN_GUIDE = { name: "Also use this tuner’s own guide" };
const found = { available: true, channel_count: 3, matched_count: 2 };

describe("the sources page", () => {
  it("lists channel sources and guide sources with their state, and who is watching", async () => {
    serve({
      "GET /api/v2/admin/tv/sources": () =>
        page([
          source(),
          source({
            id: "s2",
            name: "Roof",
            kind: "tuner",
            status: "failed",
            status_code: "unreachable",
          }),
        ]),
      "GET /api/v2/admin/tv/guide-sources": () => page([guideSource()]),
      // The channel with a stream open is read by its id; the lineup is not.
      "GET /api/v2/admin/tv/channels/{channel_id}": () => ({
        id: "ch-1",
        name: "News One",
        etag: '"c1"',
      }),
      "GET /api/v2/admin/tv/streams": () => ({
        ingests: [
          {
            id: "i1",
            channel_id: "ch-1",
            source_id: "s1",
            owner_id: "a",
            state: "ready",
            started_at: "2026-01-02T09:00:00.000Z",
            transcoding: true,
            interlaced: false,
          },
        ],
        viewers: [
          {
            session_id: "v1",
            channel_id: "ch-1",
            ingest_id: "i1",
            user_id: "5",
            profile_id: "p",
            state: "ready",
            paused: false,
            started_at: "2026-01-02T09:00:00.000Z",
            timeshift_window_seconds: 0,
          },
        ],
        scratch_bytes: 0,
        scratch_budget_bytes: 0,
      }),
    });
    open("/admin/live/sources");

    // The row's link, and who is watching's link to the source.
    for (const link of await screen.findAllByRole("link", { name: /Example provider/ })) {
      expect(link).toHaveAttribute("href", "/admin/live/sources/s1");
    }
    expect(screen.getByText("Could not reach the source.")).toBeVisible();
    fireEvent.mouseDown(await screen.findByRole("tab", { name: /^Guides/ }));
    expect(await screen.findByRole("link", { name: /Example guide/ })).toHaveAttribute(
      "href",
      "/admin/live/guide-sources/g1",
    );
    fireEvent.mouseDown(await screen.findByRole("tab", { name: /^Active streams/ }));
    expect(await screen.findByText("News One")).toBeVisible();
    expect(screen.getByRole("link", { name: /Example provider/ })).toHaveAttribute(
      "href",
      "/admin/live/sources/s1",
    );
    expect(screen.getByText("Watched by sam")).toBeVisible();
    expect(screen.getByText("Transcoding")).toBeVisible();
  });

  it("names every source that holds a refresh, with a link to apply it", async () => {
    serve({
      "GET /api/v2/admin/tv/sources": () =>
        page([
          source({
            status: "held",
            status_code: "shrank",
            present_count: 200,
            held: { listed: 20, absent: 180, new: 0, since: "2026-01-02T09:00:00.000Z" },
          }),
          source({ id: "s2", name: "Roof", kind: "tuner" }),
        ]),
      "GET /api/v2/admin/tv/guide-sources": () =>
        page([
          guideSource({
            status: "held",
            status_code: "shrank",
            channel_count: 30,
            program_count: 1200,
            held: { channels: 3, programs: 120, since: "2026-01-02T09:00:00.000Z" },
          }),
        ]),
    });
    open("/admin/live/sources");

    const notice = await screen.findByText(/2 refreshes are held/);
    const box = notice.closest("[role=status]") as HTMLElement;
    expect(within(box).getByText(/open a source to review/)).toBeVisible();
    expect(within(box).getByRole("link", { name: "Example provider" })).toHaveAttribute(
      "href",
      "/admin/live/sources/s1",
    );
    expect(within(box).getByRole("link", { name: "Example guide" })).toHaveAttribute(
      "href",
      "/admin/live/guide-sources/g1",
    );
    expect(within(box).queryByRole("link", { name: "Roof" })).toBeNull();
    expect(within(box).getByText(/180 of 200 channels as unlisted/)).toBeVisible();
  });

  it("raises no held notice while nothing is held", async () => {
    serve({
      "GET /api/v2/admin/tv/sources": () => page([source()]),
      "GET /api/v2/admin/tv/guide-sources": () => page([guideSource()]),
    });
    open("/admin/live/sources");

    expect(await screen.findByRole("link", { name: /^Example provider/ })).toBeVisible();
    expect(screen.queryByText(/refreshes? (is|are) held/)).toBeNull();
  });

  it("says a source works again while its page is open, and keeps what is typed in its form", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const failed = source({
      enabled: true,
      status: "failed",
      status_code: "file_not_found",
      consecutive_failures: 5,
      failing_since: "2026-01-02T09:00:00.000Z",
      last_refresh_at: "2026-01-02T09:00:00.000Z",
      next_retry_at: "2026-01-02T09:05:00.000Z",
    });
    let listed = failed;
    serve({
      [GET_SOURCE]: () => failed,
      "GET /api/v2/admin/tv/sources": () => page([listed]),
    });
    open("/admin/live/sources/s1");
    expect(await screen.findByText(/^Failing since/)).toBeVisible();
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Mine" } });
    // The file is back, and the server's own next try finds it.
    listed = source({ enabled: true, last_refresh_at: "2026-01-02T09:05:00.000Z" });
    await act(() => vi.advanceTimersByTimeAsync(31_000));
    expect(await screen.findByText("Last refresh succeeded")).toBeVisible();
    expect(screen.queryByText("Next retry")).toBeNull();
    expect(screen.getByLabelText("Name")).toHaveValue("Mine");
  });

  it("shows the channels a refresh the server ran by itself brought", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let listed = source({
      enabled: true,
      status: "never_refreshed",
      channel_count: 0,
      present_count: 0,
      unmapped_count: 0,
    });
    const opened = listed;
    serve({
      [GET_SOURCE]: () => opened,
      "GET /api/v2/admin/tv/sources": () => page([listed]),
      "GET /api/v2/admin/tv/sources/{source_id}/channels": () =>
        page(listed.channel_count > 0 ? [channel(1)] : []),
    });
    open("/admin/live/sources/s1");
    expect(await screen.findByText("Not refreshed yet")).toBeVisible();

    listed = source({ enabled: true, last_refresh_at: "2026-01-02T09:05:00.000Z" });
    await act(() => vi.advanceTimersByTimeAsync(31_000));
    expect(await screen.findByText("Last refresh succeeded")).toBeVisible();
    expect(await screen.findByText("Channel 1")).toBeVisible();
  });

  it("shows the channels each refresh of a guide the server ran by itself brought", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let listed = guideSource({ status: "never_refreshed", channel_count: 0, program_count: 0 });
    let named = "First";
    const opened = listed;
    serve({
      "GET /api/v2/admin/tv/guide-sources/{guide_source_id}": () => opened,
      "GET /api/v2/admin/tv/guide-sources": () => page([listed]),
      "GET /api/v2/admin/tv/guide-sources/{guide_source_id}/channels": () =>
        page([{ key: "one", display_names: [named] }]),
    });
    open("/admin/live/guide-sources/g1");
    expect(await screen.findByText(/^Not refreshed yet\. Refresh this guide source/)).toBeVisible();

    listed = guideSource({ last_refresh_at: "2026-01-02T09:05:00.000Z" });
    await act(() => vi.advanceTimersByTimeAsync(31_000));
    expect(await screen.findByText("First")).toBeVisible();
    expect(screen.queryByText(/^Not refreshed yet/)).toBeNull();

    named = "Second";
    listed = guideSource({ last_refresh_at: "2026-01-02T21:05:00.000Z" });
    await act(() => vi.advanceTimersByTimeAsync(31_000));
    expect(await screen.findByText("Second")).toBeVisible();
  });

  it("keeps the sources on screen when reading them again fails", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let fail = false;
    serve({
      "GET /api/v2/admin/tv/sources": () => {
        if (fail) throw v2Problem(503, "unavailable", "Try again.");
        return page([source()]);
      },
    });
    open("/admin/live/sources");
    expect(await screen.findByRole("link", { name: /^Example provider/ })).toBeVisible();

    fail = true;
    await act(() => vi.advanceTimersByTimeAsync(31_000));
    expect(await screen.findByText("Could not load sources.")).toBeVisible();
    expect(screen.getByRole("link", { name: /^Example provider/ })).toBeVisible();
  });

  it("offers a retry when what is being watched cannot be read", async () => {
    let fail = true;
    serve({
      "GET /api/v2/admin/tv/streams": () => {
        if (fail) throw v2Problem(503, "unavailable", "Try again.");
        return { ingests: [], viewers: [], scratch_bytes: 0, scratch_budget_bytes: 0 };
      },
    });
    open("/admin/live/sources");
    fireEvent.mouseDown(await screen.findByRole("tab", { name: /^Active streams/ }));

    expect(await screen.findByText("Could not load active streams.")).toBeVisible();
    fail = false;
    fireEvent.click(
      within(screen.getByText("Could not load active streams.").parentElement!).getByRole(
        "button",
        { name: "Retry" },
      ),
    );
    expect(await screen.findByText("No active live streams.")).toBeVisible();
  });

  it("adds a playlist source from an address, with no upload and the two required help texts", async () => {
    serve({
      "POST /api/v2/admin/tv/sources/test": () => ({
        ok: true,
        channel_count: 631,
        capacity: 0,
        rejected: [
          { reason: "duplicate", count: 2 },
          { reason: "stored_file", count: 250000 },
        ],
        truncated: false,
      }),
      "POST /api/v2/admin/tv/sources": () => source({ id: "s9" }),
      [GET_SOURCE]: () => source({ id: "s9", status: "never_refreshed", channel_count: 0 }),
      "POST /api/v2/admin/tv/sources/{source_id}/refresh": () => job("queued"),
      "GET /api/v2/admin/tv/jobs/{job_id}": () => job("queued"),
    });
    const router = open("/admin/live/sources");

    fireEvent.click(await screen.findByRole("button", { name: "Add source" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("radio", { name: /^M3U playlist/ }));
    expect(
      within(dialog).getByText(/reach any private address on this server’s network/),
    ).toBeVisible();
    expect(
      within(dialog).getByText(/keep their combined limits within that account’s limit/),
    ).toBeVisible();
    expect(dialog.querySelector('input[type="file"]')).toBeNull();

    fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));
    expect(await within(dialog).findByText("Enter a name.")).toBeVisible();
    fireEvent.change(within(dialog).getByLabelText("Name"), {
      target: { value: "Example provider" },
    });
    fireEvent.change(within(dialog).getByLabelText("Source URL"), {
      target: { value: "https://example.test/list" },
    });
    fireEvent.change(within(dialog).getByLabelText("Concurrent streams"), {
      target: { value: "2" },
    });

    fireEvent.click(within(dialog).getByRole("button", { name: "Test connection" }));
    expect(await within(dialog).findByText("Connected: 631 channels found.")).toBeVisible();
    expect(within(dialog).getByText("2 duplicate entries")).toBeVisible();
    expect(within(dialog).getByText("250,000 movies and episodes skipped")).toBeVisible();
    expect(calls("POST /api/v2/admin/tv/sources/test")[0]!.body).toEqual({
      kind: "playlist",
      playlist: { url: "https://example.test/list" },
    });

    fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));
    // A guide is offered next; its channels are read meanwhile. The dialog has
    // the focus the button had, and its new title.
    const skip = await within(dialog).findByRole("button", { name: "Skip for now" });
    await waitFor(() => expect(dialog).toHaveFocus());
    expect(dialog).toHaveAccessibleName("Add a guide");
    fireEvent.click(skip);
    await waitFor(() => expect(router.state.location.pathname).toBe("/admin/live/sources/s9"));
    expect(calls("POST /api/v2/admin/tv/sources")[0]!.body).toEqual({
      kind: "playlist",
      name: "Example provider",
      enabled: true,
      stream_limit: 2,
      playlist: { url: "https://example.test/list" },
    });
    expect(calls("POST /api/v2/admin/tv/sources/{source_id}/refresh").length).toBeGreaterThan(0);
    expect(calls("POST /api/v2/admin/tv/guide-sources")).toHaveLength(0);
  });

  it("says an address was added before once it is typed, and asks the server, which alone can tell", async () => {
    const LOOKUP = "POST /api/v2/admin/tv/sources/lookup";
    serve({
      "GET /api/v2/admin/tv/sources": () => page([source()]),
      [LOOKUP]: ({ body }) =>
        (body as { url: string }).url === "https://example.test/list?u=1"
          ? { id: source().id }
          : {},
    });
    open("/admin/live/sources");
    fireEvent.click((await screen.findAllByRole("button", { name: "Add source" }))[0]!);
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("radio", { name: /^M3U playlist/ }));
    const type = (value: string) =>
      fireEvent.change(within(dialog).getByLabelText("Source URL"), { target: { value } });
    const said = () => within(dialog).queryByText(/^Already added as/);

    // The same provider, another list: no warning. Half an address is not asked about.
    type("https://");
    type("https://example.test/list?u=2");
    await waitFor(() => expect(calls(LOOKUP)).toHaveLength(1));
    expect(said()).toBeNull();
    type("https://example.test/list?u=1");
    await waitFor(() => expect(said()).toHaveTextContent(`Already added as ${source().name}.`));
    // It is about the address it was asked for, and goes with it.
    type("https://example.test/list?u=12");
    expect(said()).toBeNull();
  });

  it.each([
    ["the server has no folder", {}, /No TV import folder is configured/],
    ["it has one", { import_dir: "/tv-import" }, /in \/tv-import/],
  ])("says where to put a file when %s", async (_, settings, said) => {
    serve({
      "GET /api/v2/admin/tv/settings": () => ({
        etag: '"s"',
        enabled: true,
        live_enabled: true,
        ...settings,
      }),
    });
    open("/admin/live/sources");
    fireEvent.click((await screen.findAllByRole("button", { name: "Add source" }))[0]!);
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("radio", { name: /^M3U playlist/ }));
    fireEvent.click(within(dialog).getByRole("radio", { name: "File on server" }));
    expect(await within(dialog).findByText(said)).toBeVisible();
  });

  it("names a file in the import folder instead of an address", async () => {
    serve({
      "POST /api/v2/admin/tv/guide-sources": () => guideSource({ id: "g9" }),
      "GET /api/v2/admin/tv/guide-sources/{guide_source_id}": () => guideSource({ id: "g9" }),
    });
    open("/admin/live/sources");
    fireEvent.mouseDown(await screen.findByRole("tab", { name: /^Guides/ }));

    fireEvent.click(await screen.findByRole("button", { name: "Add guide source" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.change(within(dialog).getByLabelText("Name"), { target: { value: "Guide" } });
    fireEvent.click(within(dialog).getByRole("radio", { name: "File on server" }));
    fireEvent.change(within(dialog).getByLabelText("File path"), {
      target: { value: "../guide.xml" },
    });
    fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));
    expect(await within(dialog).findByText(/Enter a path inside the import folder/)).toBeVisible();
    fireEvent.change(within(dialog).getByLabelText("File path"), {
      target: { value: "guides/home.xml" },
    });
    fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));
    await waitFor(() => expect(calls("POST /api/v2/admin/tv/guide-sources")).toHaveLength(1));
    expect(calls("POST /api/v2/admin/tv/guide-sources")[0]!.body).toEqual({
      name: "Guide",
      enabled: true,
      file: "guides/home.xml",
    });
  });

  it("adds a tuner with its own guide when that is asked for", async () => {
    const tuner = source({ id: "s9", kind: "tuner", name: "Roof" });
    let refuse = true;
    serve({
      "GET /api/v2/admin/tv/tuners": () => page([]),
      [CHECK]: () => found,
      "POST /api/v2/admin/tv/sources": () => tuner,
      [GET_SOURCE]: () => tuner,
      "POST /api/v2/admin/tv/sources/{source_id}/refresh": () => job("queued"),
      "GET /api/v2/admin/tv/jobs/{job_id}": () => job("queued"),
      "POST /api/v2/admin/tv/guide-sources": () => {
        if (refuse) throw v2Problem(503, "unavailable", "Try again.");
        return guideSource({ id: "g9", tuner_source_id: "s9" });
      },
    });
    const router = open("/admin/live/sources");
    fireEvent.click((await screen.findAllByRole("button", { name: "Add source" }))[0]!);
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("radio", { name: "Enter tuner address manually" }));
    fireEvent.change(within(dialog).getByLabelText("Name"), { target: { value: "Roof" } });
    const field = within(dialog).getByLabelText("Tuner address");
    fireEvent.change(field, { target: { value: "http://192.168.1.50" } });
    // Half an address is not reached for, nor is one that is not valid.
    expect(calls(CHECK)).toHaveLength(0);
    fireEvent.blur(field);
    const own = await within(dialog).findByRole("checkbox", OWN_GUIDE);
    expect(own).not.toBeChecked();
    expect(within(dialog).getByText("Listings found for 2 of 3 channels.")).toBeVisible();
    expect(calls(CHECK)[0]!.body).toEqual({ tuner: { base_url: "http://192.168.1.50" } });
    fireEvent.click(own);
    // Another address is another tuner.
    fireEvent.change(field, { target: { value: "http://192.168.1.5" } });
    expect(within(dialog).queryByRole("checkbox", OWN_GUIDE)).toBeNull();
    fireEvent.change(field, { target: { value: "http://192.168.1.50" } });
    fireEvent.blur(field);
    const again = await within(dialog).findByRole("checkbox", OWN_GUIDE);
    expect(again).not.toBeChecked();
    fireEvent.click(again);
    fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));

    // The guide failed after the tuner was added: it alone is tried again.
    expect(await within(dialog).findByText("Own guide of Roof")).toBeVisible();
    expect(within(dialog).getByRole("alert")).toBeVisible();
    refuse = false;
    fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/admin/live/sources/s9"));
    expect(calls("POST /api/v2/admin/tv/sources")).toHaveLength(1);
    const guides = calls("POST /api/v2/admin/tv/guide-sources").map((call) => call.body);
    expect(guides).toEqual([
      { name: "Roof", enabled: true, tuner_source_id: "s9" },
      { name: "Roof", enabled: true, tuner_source_id: "s9" },
    ]);
  });

  it("offers a found tuner's own guide once the server could read it", async () => {
    const answers = new Map<string, (answer: unknown) => void>();
    serve({
      "POST /api/v2/admin/tv/sources/tuner/discover": () =>
        page(
          ["A", "B", "C", "D"].map((id) => ({
            device_id: id,
            model: `Tuner ${id}`,
            tuner_count: 2,
          })),
        ),
      "POST /api/v2/admin/tv/sources/test": () => ({
        ok: true,
        channel_count: 3,
        capacity: 2,
        rejected: [],
        truncated: false,
      }),
      [CHECK]: ({ body }) =>
        new Promise((resolve) =>
          answers.set((body as { tuner: { device_id: string } }).tuner.device_id, resolve),
        ),
    });
    open("/admin/live/sources");
    fireEvent.click((await screen.findAllByRole("button", { name: "Add source" }))[0]!);
    const dialog = within(await screen.findByRole("dialog"));
    const pick = async (id: string) =>
      fireEvent.click(await dialog.findByRole("radio", { name: new RegExp(`^Tuner ${id}`) }));
    const answer = (id: string, body: unknown) => act(async () => answers.get(id)!(body));
    const checking = "Checking for this tuner’s own guide…";
    const failed = /own guide isn’t available right now/;

    await pick("A");
    expect(await dialog.findByText(checking)).toBeVisible();
    expect(dialog.queryByRole("checkbox", OWN_GUIDE)).toBeNull();
    // Another tuner is picked before the answer: it is of the one before.
    await pick("B");
    await answer("A", found);
    expect(dialog.getByText(checking)).toBeVisible();
    expect(dialog.queryByRole("checkbox", OWN_GUIDE)).toBeNull();
    // It has no guide of its own: nothing is said of one.
    await answer("B", { available: false, channel_count: 0, matched_count: 0 });
    await waitFor(() => expect(dialog.queryByText(checking)).toBeNull());
    expect(dialog.queryByText(failed)).toBeNull();
    expect(dialog.queryByRole("checkbox", OWN_GUIDE)).toBeNull();
    // Its key is refused, and waiting would not help: nothing is said either.
    await pick("C");
    await answer("C", { available: false, failure: "denied", channel_count: 0, matched_count: 0 });
    await waitFor(() => expect(dialog.queryByText(checking)).toBeNull());
    expect(dialog.queryByText(failed)).toBeNull();
    expect(dialog.queryByRole("checkbox", OWN_GUIDE)).toBeNull();
    await pick("D");
    await answer("D", {
      available: false,
      failure: "unreachable",
      channel_count: 0,
      matched_count: 0,
    });
    expect(await dialog.findByText(failed)).toBeVisible();
    expect(dialog.queryByRole("checkbox", OWN_GUIDE)).toBeNull();
    // A good connection test asks again.
    fireEvent.click(dialog.getByRole("button", { name: "Test connection" }));
    await waitFor(() => expect(calls(CHECK)).toHaveLength(5));
    await answer("D", found);
    expect(await dialog.findByRole("checkbox", OWN_GUIDE)).not.toBeChecked();

    await pick("A");
    expect(await dialog.findByRole("checkbox", OWN_GUIDE)).not.toBeChecked();
    expect(calls(CHECK).map((call) => call.body)).toEqual(
      ["A", "B", "C", "D", "D"].map((device_id) => ({ tuner: { device_id } })),
    );
  });

  it.each([
    ["the answer has grown old", 10, 3],
    ["the tuner was scanned since", 0, 4],
  ])("adds no guide for a tick whose box has gone: %s", async (_, minutes, channels) => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const tuner = source({ id: "s9", kind: "tuner", name: "Roof" });
    let answer: unknown = found;
    serve({
      "GET /api/v2/admin/tv/tuners": () => page([]),
      [CHECK]: () => answer,
      "POST /api/v2/admin/tv/sources/test": () => ({
        ok: true,
        channel_count: channels,
        capacity: 2,
        rejected: [],
        truncated: false,
      }),
      "POST /api/v2/admin/tv/sources": () => tuner,
      [GET_SOURCE]: () => tuner,
      "POST /api/v2/admin/tv/sources/{source_id}/refresh": () => job("queued"),
      "GET /api/v2/admin/tv/jobs/{job_id}": () => job("queued"),
      "POST /api/v2/admin/tv/guide-sources": () => guideSource({ id: "g9" }),
    });
    open("/admin/live/sources");
    fireEvent.click((await screen.findAllByRole("button", { name: "Add source" }))[0]!);
    const dialog = within(await screen.findByRole("dialog"));
    fireEvent.click(dialog.getByRole("radio", { name: "Enter tuner address manually" }));
    fireEvent.change(dialog.getByLabelText("Name"), { target: { value: "Roof" } });
    const field = dialog.getByLabelText("Tuner address");
    fireEvent.change(field, { target: { value: "http://192.168.1.50" } });
    fireEvent.blur(field);
    fireEvent.click(await dialog.findByRole("checkbox", OWN_GUIDE));
    // A connection test asks again.
    answer = { available: false, failure: "unreachable", channel_count: 0, matched_count: 0 };
    vi.setSystemTime(Date.now() + minutes * 60_000);
    fireEvent.click(dialog.getByRole("button", { name: "Test connection" }));
    expect(await dialog.findByText(/own guide isn’t available right now/)).toBeVisible();
    expect(dialog.queryByRole("checkbox", OWN_GUIDE)).toBeNull();
    await waitFor(() => expect(dialog.getByRole("button", { name: "Add" })).toBeEnabled());
    fireEvent.click(dialog.getByRole("button", { name: "Add" }));
    expect(await dialog.findByRole("heading", { name: "Add a guide" })).toBeVisible();
    expect(calls("POST /api/v2/admin/tv/guide-sources")).toHaveLength(0);
  });

  it("offers the own guide of the tuners that have none yet, and names the tuner of one", async () => {
    serve({
      // The gate's tuner has no guide of its own.
      [CHECK]: ({ body }) =>
        (body as { source_id: string }).source_id === "t2"
          ? found
          : { available: false, channel_count: 0, matched_count: 0 },
      "GET /api/v2/admin/tv/sources": () =>
        page([
          source(),
          source({ id: "t1", kind: "tuner", name: "Roof" }),
          source({ id: "t2", kind: "tuner", name: "Attic" }),
          source({ id: "t3", kind: "tuner", name: "Gate" }),
        ]),
      "GET /api/v2/admin/tv/guide-sources": () =>
        page([
          guideSource({ tuner_source_id: "t1" }),
          guideSource({ id: "g2", name: "Old guide", tuner_source_id: "gone" }),
        ]),
      "POST /api/v2/admin/tv/guide-sources": () => guideSource({ id: "g9" }),
      "GET /api/v2/admin/tv/guide-sources/{guide_source_id}": () => guideSource({ id: "g9" }),
    });
    open("/admin/live/sources");
    fireEvent.mouseDown(await screen.findByRole("tab", { name: /^Guides/ }));
    expect(await screen.findByText("Own guide of Roof")).toBeVisible();
    expect(screen.getByText("Own guide of a tuner that was removed")).toBeVisible();

    fireEvent.click(screen.getByRole("button", { name: "Add guide source" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.change(within(dialog).getByLabelText("Name"), { target: { value: "Attic guide" } });
    fireEvent.click(await within(dialog).findByRole("radio", { name: "Tuner’s own guide" }));
    expect(within(dialog).getByText("Own guide of Attic")).toBeVisible();
    fireEvent.click(within(dialog).getByRole("button", { name: "Add" }));
    await waitFor(() => expect(calls("POST /api/v2/admin/tv/guide-sources")).toHaveLength(1));
    expect(calls("POST /api/v2/admin/tv/guide-sources")[0]!.body).toEqual({
      name: "Attic guide",
      enabled: true,
      tuner_source_id: "t2",
    });
  });

  it("names the tuner chosen when another guide source takes it", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let guides = [guideSource({ id: "g2", name: "Old guide" })];
    serve({
      [CHECK]: () => found,
      "GET /api/v2/admin/tv/sources": () =>
        page([
          source({ id: "t1", kind: "tuner", name: "Roof" }),
          source({ id: "t2", kind: "tuner", name: "Attic" }),
        ]),
      "GET /api/v2/admin/tv/guide-sources": () => page(guides),
    });
    open("/admin/live/sources");
    fireEvent.mouseDown(await screen.findByRole("tab", { name: /^Guides/ }));
    fireEvent.click(await screen.findByRole("button", { name: "Add guide source" }));
    const dialog = within(await screen.findByRole("dialog"));
    fireEvent.click(await dialog.findByRole("radio", { name: "Tuner’s own guide" }));
    expect(await dialog.findByRole("combobox")).toHaveTextContent("Roof");
    guides = [guideSource({ id: "g3", tuner_source_id: "t1" })];
    await act(() => vi.advanceTimersByTimeAsync(31_000));
    expect(await dialog.findByText("Own guide of Roof")).toBeVisible();
    expect(dialog.queryByText("Own guide of Attic")).toBeNull();
  });

  it("asks for a tuner's own guide when its address is replaced, not when the page opens", async () => {
    const own = guideSource({ tuner_source_id: "t1" });
    let list = (_: unknown) => {};
    let answer = (_: string) => {};
    serve({
      [CHECK]: () =>
        new Promise((resolve) => {
          answer = (failure) =>
            resolve({ available: false, failure, channel_count: 0, matched_count: 0 });
        }),
      "GET /api/v2/admin/tv/sources": () =>
        page([
          source({ id: "t1", kind: "tuner", name: "Roof" }),
          source({ id: "t2", kind: "tuner", name: "Attic" }),
        ]),
      "GET /api/v2/admin/tv/guide-sources/{guide_source_id}": () => own,
      "GET /api/v2/admin/tv/guide-sources": () => new Promise((resolve) => (list = resolve)),
    });
    const checking = "Checking for this tuner’s own guide…";
    const failed = /own guide isn’t available right now/;
    open("/admin/live/guide-sources/g1");
    expect(await screen.findAllByText("Own guide of Roof")).not.toHaveLength(0);
    expect(calls(CHECK)).toHaveLength(0);
    fireEvent.click(screen.getByRole("button", { name: /^Replace/ }));
    // Until it is known which tuners have a guide source, none is asked.
    await act(async () => {});
    expect(calls(CHECK)).toHaveLength(0);
    await act(async () => list(page([own])));
    expect(await screen.findByText(checking)).toBeVisible();
    await act(async () => answer("denied"));
    await waitFor(() => expect(screen.queryByText(checking)).toBeNull());
    expect(screen.queryByText(failed)).toBeNull();
    expect(screen.queryByRole("radio", { name: "Tuner’s own guide" })).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Keep current address" }));
    fireEvent.click(screen.getByRole("button", { name: /^Replace/ }));
    expect(await screen.findByText(checking)).toBeVisible();
    await act(async () => answer("unreachable"));
    expect(await screen.findByText(failed)).toBeVisible();
    // Never its own tuner: that would download its guide between its refreshes.
    expect(calls(CHECK).map((call) => call.body)).toEqual([
      { source_id: "t2" },
      { source_id: "t2" },
    ]);
  });

  it("shows the first read of a tuner's own guide just added, and leaves it to the server", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let listed = guideSource({
      tuner_source_id: "t1",
      status: "never_refreshed",
      channel_count: 0,
      program_count: 0,
    });
    const opened = listed;
    serve({
      "GET /api/v2/admin/tv/guide-sources/{guide_source_id}": () => opened,
      "GET /api/v2/admin/tv/guide-sources": () => page([listed]),
      "GET /api/v2/admin/tv/guide-sources/{guide_source_id}/channels": () =>
        page([{ key: "5.1", display_names: ["WAAA"] }]),
    });
    open({ pathname: "/admin/live/guide-sources/g1", state: { justAdded: true } });
    expect(await screen.findByText("Not refreshed yet")).toBeVisible();
    listed = guideSource({ tuner_source_id: "t1", last_refresh_at: "2026-01-02T09:05:00.000Z" });
    await act(() => vi.advanceTimersByTimeAsync(4_000));
    expect(await screen.findByText("Last refresh succeeded")).toBeVisible();
    expect(await screen.findByText("WAAA")).toBeVisible();
    expect(calls("POST /api/v2/admin/tv/guide-sources/{guide_source_id}/refresh")).toHaveLength(0);
  });

  it("stops looking for a first read that does not come", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const waiting = guideSource({ tuner_source_id: "t1", status: "never_refreshed" });
    serve({
      "GET /api/v2/admin/tv/guide-sources/{guide_source_id}": () => waiting,
      "GET /api/v2/admin/tv/guide-sources": () => page([waiting]),
    });
    open({ pathname: "/admin/live/guide-sources/g1", state: { justAdded: true } });
    expect(await screen.findByText("Not refreshed yet")).toBeVisible();
    await act(() => vi.advanceTimersByTimeAsync(180_000));
    const asked = calls("GET /api/v2/admin/tv/guide-sources").length;
    await act(() => vi.advanceTimersByTimeAsync(60_000));
    // The list is read as on any other page, about twice a minute.
    expect(calls("GET /api/v2/admin/tv/guide-sources").length - asked).toBeLessThan(4);
  });
});
