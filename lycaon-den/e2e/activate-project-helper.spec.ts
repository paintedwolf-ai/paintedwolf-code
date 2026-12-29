import { expect } from "@playwright/test";
import { activateProject, findProjectListRow, modelIndependentWebE2e } from "./helpers.ts";

modelIndependentWebE2e.describe("activateProject helper boot-resume and identity controls", () => {
  modelIndependentWebE2e("returns immediately when target project nav is already focused before Home All", async ({ page }) => {
    await page.setContent(`
      <div data-testid="shell" data-contributions-ready="true">
        <div data-testid="focused-project-nav" data-project-id="proj-target">Target</div>
      </div>
    `);

    await activateProject(page, "proj-target");
    await expect(page.locator('[data-testid="focused-project-nav"][data-project-id="proj-target"]')).toBeVisible();
  });

  modelIndependentWebE2e("handles boot resume during Home All click", async ({ page }) => {
    await page.setContent(`
      <div data-testid="shell" data-contributions-ready="true">
        <div data-testid="home-nav">
          <button data-testid="home-nav-all" type="button">All</button>
        </div>
        <div data-testid="home-view">
          <div data-testid="home-grid-overflow">Overflow</div>
        </div>
      </div>
      <script>
        document.querySelector('[data-testid="home-nav-all"]').addEventListener('click', () => {
          const shell = document.querySelector('[data-testid="shell"]');
          shell.innerHTML = '<div data-testid="focused-project-nav" data-project-id="proj-target">Target</div>';
        });
      </script>
    `);

    await activateProject(page, "proj-target");
    await expect(page.locator('[data-testid="focused-project-nav"][data-project-id="proj-target"]')).toBeVisible();
  });

  modelIndependentWebE2e("handles boot resume after Home All click while awaiting home-list", async ({ page }) => {
    await page.setContent(`
      <div data-testid="shell" data-contributions-ready="true">
        <div data-testid="home-nav">
          <button data-testid="home-nav-all" type="button">All</button>
        </div>
        <div data-testid="home-view">
          <div data-testid="home-grid-overflow">Overflow</div>
        </div>
      </div>
      <script>
        document.querySelector('[data-testid="home-nav-all"]').addEventListener('click', () => {
          requestAnimationFrame(() => requestAnimationFrame(() => {
            const shell = document.querySelector('[data-testid="shell"]');
            shell.innerHTML = '<div data-testid="focused-project-nav" data-project-id="proj-target">Target</div>';
          }));
        });
      </script>
    `);

    await activateProject(page, "proj-target");
    await expect(page.locator('[data-testid="focused-project-nav"][data-project-id="proj-target"]')).toBeVisible();
  });

  modelIndependentWebE2e("does not accept another project nav and requires requested project identity", async ({ page }) => {
    await page.setContent(`
      <div data-testid="shell" data-contributions-ready="true">
        <button data-testid="nav-brand" type="button">Brand</button>
        <div id="stage">
          <div data-testid="focused-project-nav" data-project-id="proj-other">Other</div>
        </div>
      </div>
      <script>
        window.__steps = [];
        const stage = document.getElementById('stage');
        document.querySelector('[data-testid="nav-brand"]').addEventListener('click', () => {
          window.__steps.push('nav-brand');
          stage.innerHTML = \`
            <div data-testid="home-nav">
              <button data-testid="home-nav-all" type="button">All</button>
            </div>
            <div data-testid="home-view">
              <div data-testid="home-grid-overflow">Overflow</div>
            </div>
          \`;
          document.querySelector('[data-testid="home-nav-all"]').addEventListener('click', (event) => {
            window.__steps.push('home-nav-all');
            event.currentTarget.setAttribute('aria-current', 'page');
            const view = document.querySelector('[data-testid="home-view"]');
            view.innerHTML = \`
              <div data-testid="home-list">
                <div data-testid="project-list-row-proj-target">
                  <button class="project-list-row__name" type="button">Target Project</button>
                </div>
              </div>
            \`;
            document.querySelector('.project-list-row__name').addEventListener('click', () => {
              window.__steps.push('row-click');
              // Initially leave the old project nav mounted, then switch to the requested project identity.
              stage.innerHTML = '<div data-testid="focused-project-nav" data-project-id="proj-other">Other</div>';
              requestAnimationFrame(() => requestAnimationFrame(() => {
                window.__steps.push('target-mounted');
                stage.innerHTML = '<div data-testid="focused-project-nav" data-project-id="proj-target">Target</div>';
              }));
            });
          });
        });
      </script>
    `);

    await activateProject(page, "proj-target");
    await expect(page.locator('[data-testid="focused-project-nav"][data-project-id="proj-target"]')).toBeVisible();
    const steps = await page.evaluate(() => (window as unknown as { __steps: string[] }).__steps);
    expect(steps).toEqual(["nav-brand", "home-nav-all", "row-click", "target-mounted"]);
  });

  modelIndependentWebE2e("activates a project directly from its Home card and waits for delayed nav identity", async ({ page }) => {
    await page.setContent(`
      <div data-testid="shell" data-contributions-ready="true">
        <div id="stage">
          <div data-testid="home-view">
            <div data-testid="project-card-proj-direct">
              <button type="button">Direct Project</button>
            </div>
          </div>
        </div>
      </div>
      <script>
        window.__directSteps = [];
        const stage = document.getElementById('stage');
        document.querySelector('[data-testid="project-card-proj-direct"] button').addEventListener('click', () => {
          window.__directSteps.push('card-click');
          setTimeout(() => {
            window.__directSteps.push('direct-mounted');
            stage.innerHTML = '<div data-testid="focused-project-nav" data-project-id="proj-direct">Direct</div>';
          }, 30);
        });
      </script>
    `);

    await activateProject(page, "proj-direct");
    await expect(page.locator('[data-testid="focused-project-nav"][data-project-id="proj-direct"]')).toBeVisible();
    const steps = await page.evaluate(() => (window as unknown as { __directSteps: string[] }).__directSteps);
    expect(steps).toEqual(["card-click", "direct-mounted"]);
  });

  modelIndependentWebE2e("findProjectListRow preserves aria-current page control on Home All", async ({ page }) => {
    await page.setContent(`
      <div data-testid="shell" data-contributions-ready="true">
        <div data-testid="home-nav">
          <button data-testid="home-nav-all" type="button">All</button>
        </div>
        <div data-testid="home-view"></div>
      </div>
      <script>
        document.querySelector('[data-testid="home-nav-all"]').addEventListener('click', (event) => {
          event.currentTarget.setAttribute('aria-current', 'page');
          document.querySelector('[data-testid="home-view"]').innerHTML = \`
            <div data-testid="home-list">
              <div data-testid="project-list-row-proj-table">
                <span class="project-list-row__name">Table Project</span>
              </div>
            </div>
          \`;
        });
      </script>
    `);

    const row = await findProjectListRow(page, "proj-table");
    await expect(row).toBeVisible();
    await expect(page.getByTestId("home-nav-all")).toHaveAttribute("aria-current", "page");
  });
});
