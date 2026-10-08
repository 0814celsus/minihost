library(shiny)
library(bslib)

sales_file <- Sys.getenv("SALES_FILE", "/data/sales.csv")

load_sales <- function() {
  if (!file.exists(sales_file)) return(NULL)
  d <- read.csv(sales_file)
  d$date <- as.Date(d$date)
  d
}

ui <- page_sidebar(
  title = "Sales",
  sidebar = sidebar(
    checkboxGroupInput("regions", "Regions", c("North", "South", "East", "West"),
                       selected = c("North", "South", "East", "West")),
    textOutput("who")
  ),
  card(card_header("Daily revenue"), plotOutput("plot")),
  card(card_header("Totals"), tableOutput("totals"))
)

server <- function(input, output, session) {
  sales <- reactivePoll(60000, session, function() file.mtime(sales_file), load_sales)

  output$who <- renderText({
    user <- session$request$HTTP_X_PLATFORM_USER
    if (is.null(user)) "" else paste("Signed in as", user)
  })

  filtered <- reactive({
    d <- sales()
    validate(need(!is.null(d), "No data yet: run the refresh-data job once."))
    d[d$region %in% input$regions, ]
  })

  output$plot <- renderPlot({
    d <- filtered()
    plot(NULL, xlim = range(d$date), ylim = range(d$revenue), xlab = "", ylab = "Revenue")
    for (r in unique(d$region)) with(d[d$region == r, ], lines(date, revenue, col = match(r, input$regions) + 1, lwd = 2))
    legend("topleft", legend = unique(d$region), col = seq_along(unique(d$region)) + 1, lwd = 2, bty = "n")
  })

  output$totals <- renderTable(aggregate(revenue ~ region, filtered(), sum))
}

shinyApp(ui, server)
