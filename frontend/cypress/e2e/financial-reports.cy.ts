describe('financial reports', () => {
  it('logs in and prints reports to pdf', () => {
    const username = Cypress.env('APP_USER');
    const password = Cypress.env('APP_PASS');

    cy.visit('/');
    cy.get('input[name="username"]').type(username);
    cy.get('input[name="password"]').type(password);
    cy.get('button[type="submit"]').click();

    cy.contains('a', 'Reports').click();
    cy.contains('h1', 'Financial Reports').should('be.visible');
    cy.get('.reports-loading').should('not.exist');
    cy.get('.reports-chart').should('be.visible');

    cy.then(() =>
      Cypress.automation('remote:debugger:protocol', {
        command: 'Page.printToPDF',
        params: {
          printBackground: true,
          preferCSSPageSize: true,
          landscape: false,
        },
      })
    ).then((pdf) => {
      if (!pdf || !pdf.data) {
        throw new Error('Print to PDF failed to return data');
      }
      cy.writeFile('cypress/downloads/financial-reports.pdf', pdf.data, 'base64');
    });
  });
});
