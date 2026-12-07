package tests

import (
	"testing"
)

// SQLTestCase is one query whose penguin result is compared with PostgreSQL.
type SQLTestCase struct {
	Name  string
	Query string
	// KnownDiff, when set, says why penguin's numbers are known to drift from
	// PostgreSQL on this query. The case is skipped only while everything else
	// matches (both succeed with the same tags, row count and text values) and
	// numeric columns agree within knownDiffTolerance. Any other divergence
	// still fails, and so does an exact match, so the entry gets removed.
	KnownDiff string
}

// knownDiffFloat32 covers penguin storing FLOAT as single precision, where
// PostgreSQL FLOAT is double precision, so aggregates such as avg drift.
const knownDiffFloat32 = "FLOAT is float4 in penguin but float8 in PostgreSQL"

// knownDiffTolerance is the relative numeric tolerance a KnownDiff case must
// still meet. Single precision values are off by about 1e-8 here, so this
// leaves margin while still catching a genuinely wrong result.
const knownDiffTolerance = 1e-6

// SQLScenario defines a domain test suite with its SQL fixture file and test cases.
type SQLScenario struct {
	Name        string
	FixtureFile string
	Cases       []SQLTestCase
}

// TestSQLRegression is a differential test. Each fixture is loaded into a
// fresh penguin server and into its own database on a live PostgreSQL
// reference (see postgresReference), every case runs on both, and the results
// are compared. No expected output is stored. Without a reference, cases only
// check that penguin runs them without error and are then skipped.
func TestSQLRegression(t *testing.T) {
	for _, sc := range getSQLRegressionScenarios() {
		t.Run(sc.Name, func(t *testing.T) {
			t.Parallel()

			ref, noRefReason := postgresReference(t)
			var pg *pgSession
			if ref != nil {
				pg = ref.newSession(t)
			}

			conn, _, cleanup := setupIntegrationServer(t)
			defer cleanup()

			performHandshake(t, conn)
			loadAndExecuteFixture(t, conn, pg, sc.FixtureFile)

			for _, tc := range sc.Cases {
				t.Run(tc.Name, func(t *testing.T) {
					got, err := sendQuery(conn, tc.Query)
					if err != nil {
						t.Fatalf("unexpected query protocol error: %v", err)
					}
					if pg == nil {
						for _, r := range got {
							if r.Err != nil {
								t.Fatalf("unexpected SQL error: %v", r.Err)
							}
						}
						t.Skipf("ran on penguin only, no PostgreSQL reference: %s", noRefReason)
					}

					want, err := pg.exec(tc.Query)
					if err != nil {
						t.Fatalf("PostgreSQL reference failed: %v", err)
					}
					diff := diffStatement(tc.Query, got, want, numericTolerance)
					switch {
					case diff == "" && tc.KnownDiff != "":
						t.Errorf("now matches PostgreSQL; remove KnownDiff %q", tc.KnownDiff)
					case diff == "":
					case tc.KnownDiff == "":
						t.Errorf("penguin diverges from PostgreSQL\nquery: %s\n%s", tc.Query, diff)
					default:
						if loose := diffStatement(tc.Query, got, want, knownDiffTolerance); loose != "" {
							t.Errorf("penguin diverges from PostgreSQL beyond the known difference (%s)\nquery: %s\n%s",
								tc.KnownDiff, tc.Query, loose)
						} else {
							t.Skipf("known divergence from PostgreSQL (%s)\n%s", tc.KnownDiff, diff)
						}
					}
				})
			}
		})
	}
}

func getSQLRegressionScenarios() []SQLScenario {
	return []SQLScenario{
		{
			Name:        "ecommerce",
			FixtureFile: "ecommerce.sql",
			Cases: []SQLTestCase{
				{
					Name:  "q01_select_id_name_email_from_users_order_by",
					Query: "SELECT id, name, email FROM users ORDER BY id ASC;",
				},
				{
					Name:  "q02_select_id_name_age_country_from_users_wh",
					Query: "SELECT id, name, age, country FROM users WHERE age >= 30 ORDER BY age DESC;",
				},
				{
					Name:  "q03_select_id_title_price_from_products_wher",
					Query: "SELECT id, title, price FROM products WHERE category = 'Electronics' ORDER BY price DESC;",
				},
				{
					Name:  "q04_select_id_title_stock_from_products_wher",
					Query: "SELECT id, title, stock FROM products WHERE stock < 30 ORDER BY id ASC;",
				},
				{
					Name:  "q05_select_id_user_id_total_amount_status_fr",
					Query: "SELECT id, user_id, total_amount, status FROM orders WHERE status = 'COMPLETED' ORDER BY total_amount DESC, id ASC;",
				},
				{
					Name:  "q06_select_id_user_id_order_date_from_orders",
					Query: "SELECT id, user_id, order_date FROM orders WHERE status = 'PENDING' ORDER BY id ASC;",
				},
				{
					Name:  "q07_select_count_from_users",
					Query: "SELECT count(*) FROM users;",
				},
				{
					Name:  "q08_select_count_from_products_where_categor",
					Query: "SELECT count(*) FROM products WHERE category = 'Electronics';",
				},
				{
					Name:      "q09_select_min_price_max_price_avg_price_fro",
					Query:     "SELECT min(price), max(price), avg(price) FROM products;",
					KnownDiff: knownDiffFloat32,
				},
				{
					Name:  "q10_select_sum_total_amount_from_orders_wher",
					Query: "SELECT sum(total_amount) FROM orders WHERE status = 'COMPLETED';",
				},
				{
					Name:  "q11_select_category_count_from_products_grou",
					Query: "SELECT category, count(*) FROM products GROUP BY category ORDER BY category ASC;",
				},
				{
					Name:  "q12_select_country_count_from_users_group_by",
					Query: "SELECT country, count(*) FROM users GROUP BY country ORDER BY country ASC;",
				},
				{
					Name:  "q13_select_status_count_from_orders_group_by",
					Query: "SELECT status, count(*) FROM orders GROUP BY status ORDER BY status ASC;",
				},
				{
					Name:  "q14_select_id_name_from_users_where_country",
					Query: "SELECT id, name FROM users WHERE country = 'USA' AND age < 35 ORDER BY id ASC;",
				},
				{
					Name:  "q15_select_id_title_price_from_products_wher",
					Query: "SELECT id, title, price FROM products WHERE category = 'Furniture' OR price > 100.00 ORDER BY id ASC;",
				},
				{
					Name:  "q16_select_id_name_from_users_where_not_coun",
					Query: "SELECT id, name FROM users WHERE NOT (country = 'USA') ORDER BY id ASC;",
				},
				{
					Name:  "q17_select_id_title_price_from_products_orde",
					Query: "SELECT id, title, price FROM products ORDER BY price DESC LIMIT 5;",
				},
				{
					Name:  "q18_select_id_name_age_from_users_order_by_a",
					Query: "SELECT id, name, age FROM users ORDER BY age ASC, id ASC LIMIT 5 OFFSET 5;",
				},
				{
					Name:  "q19_select_users_id_users_name_orders_id_ord",
					Query: "SELECT users.id, users.name, orders.id, orders.total_amount FROM users INNER JOIN orders ON users.id = orders.user_id ORDER BY users.id ASC;",
				},
				{
					Name:  "q20_select_orders_id_orders_order_date_order",
					Query: "SELECT orders.id, orders.order_date, order_items.product_id, order_items.quantity FROM orders INNER JOIN order_items ON orders.id = order_items.order_id ORDER BY orders.id ASC, order_items.id ASC;",
				},
				{
					Name:  "q21_select_products_id_products_title_order",
					Query: "SELECT products.id, products.title, order_items.order_id, order_items.quantity FROM products INNER JOIN order_items ON products.id = order_items.product_id ORDER BY products.id ASC, order_items.order_id ASC;",
				},
				{
					Name:  "q22_select_count_from_order_items_where_unit",
					Query: "SELECT count(*) FROM order_items WHERE unit_price > 50.00;",
				},
			},
		},
		{
			Name:        "hr_payroll",
			FixtureFile: "hr_payroll.sql",
			Cases: []SQLTestCase{
				{
					Name:  "q01_select_id_dept_name_location_budget_from",
					Query: "SELECT id, dept_name, location, budget FROM departments ORDER BY id ASC;",
				},
				{
					Name:  "q02_select_id_first_name_last_name_job_title",
					Query: "SELECT id, first_name, last_name, job_title FROM employees WHERE dept_id = 1 ORDER BY id ASC;",
				},
				{
					Name:  "q03_select_emp_id_salary_bonus_from_salaries",
					Query: "SELECT emp_id, salary, bonus FROM salaries WHERE salary >= 100000.00 ORDER BY salary DESC;",
				},
				{
					Name:  "q04_select_id_project_name_status_from_proje",
					Query: "SELECT id, project_name, status FROM projects WHERE status = 'IN_PROGRESS' ORDER BY id ASC;",
				},
				{
					Name:  "q05_select_count_from_employees",
					Query: "SELECT count(*) FROM employees;",
				},
				{
					Name:  "q06_select_dept_id_count_from_employees_grou",
					Query: "SELECT dept_id, count(*) FROM employees GROUP BY dept_id ORDER BY dept_id ASC;",
				},
				{
					Name:  "q07_select_min_salary_max_salary_avg_salary",
					Query: "SELECT min(salary), max(salary), avg(salary) FROM salaries;",
				},
				{
					Name:  "q08_select_sum_budget_from_departments",
					Query: "SELECT sum(budget) FROM departments;",
				},
				{
					Name:  "q09_select_emp_id_salary_bonus_from_salaries",
					Query: "SELECT emp_id, salary + bonus FROM salaries ORDER BY emp_id ASC LIMIT 10;",
				},
				{
					Name:  "q10_select_employees_id_employees_first_name",
					Query: "SELECT employees.id, employees.first_name, employees.last_name, departments.dept_name FROM employees INNER JOIN departments ON employees.dept_id = departments.id ORDER BY employees.id ASC;",
				},
				{
					Name:  "q11_select_employees_id_employees_first_name",
					Query: "SELECT employees.id, employees.first_name, salaries.salary, salaries.bonus FROM employees INNER JOIN salaries ON employees.id = salaries.emp_id ORDER BY employees.id ASC;",
				},
				{
					Name:  "q12_select_departments_dept_name_projects_pr",
					Query: "SELECT departments.dept_name, projects.project_name, projects.status FROM departments INNER JOIN projects ON departments.id = projects.dept_id ORDER BY departments.id ASC, projects.id ASC;",
				},
				{
					Name:  "q13_select_employees_first_name_employees_la",
					Query: "SELECT employees.first_name, employees.last_name FROM employees WHERE job_title = 'Sales Rep' OR job_title = 'Account Executive' ORDER BY employees.id ASC;",
				},
				{
					Name:  "q14_select_id_first_name_last_name_from_empl",
					Query: "SELECT id, first_name, last_name FROM employees WHERE NOT (dept_id = 1) ORDER BY id ASC;",
				},
				{
					Name:  "q15_select_id_first_name_hire_date_from_empl",
					Query: "SELECT id, first_name, hire_date FROM employees ORDER BY hire_date ASC LIMIT 5;",
				},
				{
					Name:  "q16_select_id_first_name_hire_date_from_empl",
					Query: "SELECT id, first_name, hire_date FROM employees ORDER BY hire_date ASC LIMIT 5 OFFSET 5;",
				},
			},
		},
		{
			Name:        "academics",
			FixtureFile: "academics.sql",
			Cases: []SQLTestCase{
				{
					Name:  "q01_select_id_name_gpa_from_students_order_b",
					Query: "SELECT id, name, gpa FROM students ORDER BY id ASC;",
				},
				{
					Name:  "q02_select_id_name_gpa_from_students_where_g",
					Query: "SELECT id, name, gpa FROM students WHERE gpa >= 3.50 ORDER BY gpa DESC, id ASC;",
				},
				{
					Name:  "q03_select_id_course_name_credits_from_cours",
					Query: "SELECT id, course_name, credits FROM courses WHERE credits = 4 ORDER BY id ASC;",
				},
				{
					Name:  "q04_select_id_name_department_from_instructo",
					Query: "SELECT id, name, department FROM instructors ORDER BY id ASC;",
				},
				{
					Name:  "q05_select_count_from_students",
					Query: "SELECT count(*) FROM students;",
				},
				{
					Name:  "q06_select_count_from_students_where_enrollm",
					Query: "SELECT count(*) FROM students WHERE enrollment_year = 2023;",
				},
				{
					Name:      "q07_select_min_gpa_max_gpa_avg_gpa_from_stud",
					Query:     "SELECT min(gpa), max(gpa), avg(gpa) FROM students;",
					KnownDiff: knownDiffFloat32,
				},
				{
					Name:  "q08_select_avg_score_from_enrollments",
					Query: "SELECT avg(score) FROM enrollments;",
				},
				{
					Name:  "q09_select_course_id_count_from_enrollments",
					Query: "SELECT course_id, count(*) FROM enrollments GROUP BY course_id ORDER BY course_id ASC;",
				},
				{
					Name:  "q10_select_grade_count_from_enrollments_grou",
					Query: "SELECT grade, count(*) FROM enrollments GROUP BY grade ORDER BY grade ASC;",
				},
				{
					Name:  "q11_select_students_id_students_name_enrollm",
					Query: "SELECT students.id, students.name, enrollments.course_id, enrollments.grade FROM students INNER JOIN enrollments ON students.id = enrollments.student_id ORDER BY students.id ASC, enrollments.course_id ASC;",
				},
				{
					Name:  "q12_select_instructors_name_courses_course_n",
					Query: "SELECT instructors.name, courses.course_name FROM instructors INNER JOIN courses ON instructors.id = courses.instructor_id ORDER BY instructors.id ASC, courses.id ASC;",
				},
				{
					Name:  "q13_select_students_name_students_gpa_from_s",
					Query: "SELECT students.name, students.gpa FROM students WHERE gpa > 3.00 AND enrollment_year >= 2022 ORDER BY gpa DESC, students.id ASC;",
				},
				{
					Name:  "q14_select_id_name_from_students_where_enrol",
					Query: "SELECT id, name FROM students WHERE enrollment_year = 2021 OR enrollment_year = 2024 ORDER BY id ASC;",
				},
				{
					Name:  "q15_select_id_name_gpa_from_students_order_b",
					Query: "SELECT id, name, gpa FROM students ORDER BY gpa DESC, id ASC LIMIT 5;",
				},
				{
					Name:  "q16_select_id_name_gpa_from_students_order_b",
					Query: "SELECT id, name, gpa FROM students ORDER BY gpa DESC, id ASC LIMIT 5 OFFSET 5;",
				},
			},
		},
		{
			Name:        "library",
			FixtureFile: "library.sql",
			Cases: []SQLTestCase{
				{
					Name:  "q01_select_id_name_country_from_authors_orde",
					Query: "SELECT id, name, country FROM authors ORDER BY id ASC;",
				},
				{
					Name:  "q02_select_id_title_genre_pub_year_from_book",
					Query: "SELECT id, title, genre, pub_year FROM books WHERE genre = 'Fantasy' ORDER BY pub_year ASC, id ASC;",
				},
				{
					Name:  "q03_select_id_title_pub_year_from_books_wher",
					Query: "SELECT id, title, pub_year FROM books WHERE pub_year < 1950 ORDER BY pub_year ASC;",
				},
				{
					Name:  "q04_select_id_name_card_number_from_borrower",
					Query: "SELECT id, name, card_number FROM borrowers WHERE active = true ORDER BY id ASC;",
				},
				{
					Name:  "q05_select_id_book_id_borrower_id_returned_f",
					Query: "SELECT id, book_id, borrower_id, returned FROM loans WHERE returned = false ORDER BY id ASC;",
				},
				{
					Name:  "q06_select_count_from_books",
					Query: "SELECT count(*) FROM books;",
				},
				{
					Name:  "q07_select_count_from_books_where_author_id",
					Query: "SELECT count(*) FROM books WHERE author_id = 5;",
				},
				{
					Name:  "q08_select_min_pub_year_max_pub_year_from_bo",
					Query: "SELECT min(pub_year), max(pub_year) FROM books;",
				},
				{
					Name:  "q09_select_genre_count_from_books_group_by_g",
					Query: "SELECT genre, count(*) FROM books GROUP BY genre ORDER BY genre ASC;",
				},
				{
					Name:  "q10_select_author_id_count_from_books_group",
					Query: "SELECT author_id, count(*) FROM books GROUP BY author_id ORDER BY author_id ASC;",
				},
				{
					Name:  "q11_select_books_id_books_title_authors_name",
					Query: "SELECT books.id, books.title, authors.name FROM books INNER JOIN authors ON books.author_id = authors.id ORDER BY books.id ASC;",
				},
				{
					Name:  "q12_select_loans_id_books_title_borrowers_na",
					Query: "SELECT loans.id, books.title, borrowers.name FROM loans INNER JOIN books ON loans.book_id = books.id INNER JOIN borrowers ON loans.borrower_id = borrowers.id ORDER BY loans.id ASC;",
				},
				{
					Name:  "q13_select_id_title_from_books_where_genre_h",
					Query: "SELECT id, title FROM books WHERE genre = 'Horror' AND pub_year > 1980 ORDER BY id ASC;",
				},
				{
					Name:  "q14_select_id_title_from_books_where_genre_m",
					Query: "SELECT id, title FROM books WHERE genre = 'Mystery' OR pub_year < 1940 ORDER BY id ASC;",
				},
				{
					Name:  "q15_select_id_title_pub_year_from_books_orde",
					Query: "SELECT id, title, pub_year FROM books ORDER BY pub_year ASC, id ASC LIMIT 5;",
				},
				{
					Name:  "q16_select_id_title_pub_year_from_books_orde",
					Query: "SELECT id, title, pub_year FROM books ORDER BY pub_year ASC, id ASC LIMIT 5 OFFSET 5;",
				},
			},
		},
		{
			Name:        "banking",
			FixtureFile: "banking.sql",
			Cases: []SQLTestCase{
				{
					Name:  "q01_select_id_branch_name_city_from_branches",
					Query: "SELECT id, branch_name, city FROM branches ORDER BY id ASC;",
				},
				{
					Name:  "q02_select_id_name_credit_score_from_custome",
					Query: "SELECT id, name, credit_score FROM customers WHERE credit_score >= 750 ORDER BY credit_score DESC, id ASC;",
				},
				{
					Name:  "q03_select_id_customer_id_account_type_balan",
					Query: "SELECT id, customer_id, account_type, balance FROM accounts WHERE balance >= 10000.00 ORDER BY balance DESC;",
				},
				{
					Name:  "q04_select_id_account_id_txn_type_amount_fro",
					Query: "SELECT id, account_id, txn_type, amount FROM transactions WHERE txn_type = 'DEPOSIT' ORDER BY amount DESC;",
				},
				{
					Name:  "q05_select_count_from_customers",
					Query: "SELECT count(*) FROM customers;",
				},
				{
					Name:  "q06_select_count_from_accounts_where_account",
					Query: "SELECT count(*) FROM accounts WHERE account_type = 'SAVINGS';",
				},
				{
					Name:  "q07_select_min_balance_max_balance_avg_balan",
					Query: "SELECT min(balance), max(balance), avg(balance) FROM accounts;",
				},
				{
					Name:  "q08_select_sum_amount_from_transactions_wher",
					Query: "SELECT sum(amount) FROM transactions WHERE txn_type = 'DEPOSIT';",
				},
				{
					Name:  "q09_select_account_type_count_from_accounts",
					Query: "SELECT account_type, count(*) FROM accounts GROUP BY account_type ORDER BY account_type ASC;",
				},
				{
					Name:  "q10_select_branch_id_count_from_customers_gr",
					Query: "SELECT branch_id, count(*) FROM customers GROUP BY branch_id ORDER BY branch_id ASC;",
				},
				{
					Name:  "q11_select_customers_id_customers_name_accou",
					Query: "SELECT customers.id, customers.name, accounts.account_type, accounts.balance FROM customers INNER JOIN accounts ON customers.id = accounts.customer_id ORDER BY customers.id ASC, accounts.id ASC;",
				},
				{
					Name:  "q12_select_accounts_id_customers_name_transa",
					Query: "SELECT accounts.id, customers.name, transactions.txn_type, transactions.amount FROM accounts INNER JOIN customers ON accounts.customer_id = customers.id INNER JOIN transactions ON accounts.id = transactions.account_id ORDER BY accounts.id ASC, transactions.id ASC;",
				},
				{
					Name:  "q13_select_id_name_credit_score_from_custome",
					Query: "SELECT id, name, credit_score FROM customers WHERE credit_score > 700 AND branch_id = 1 ORDER BY id ASC;",
				},
				{
					Name:  "q14_select_id_customer_id_balance_from_accou",
					Query: "SELECT id, customer_id, balance FROM accounts WHERE account_type = 'CHECKING' OR balance > 50000.00 ORDER BY id ASC;",
				},
				{
					Name:  "q15_select_id_name_credit_score_from_custome",
					Query: "SELECT id, name, credit_score FROM customers ORDER BY credit_score DESC, id ASC LIMIT 5;",
				},
				{
					Name:  "q16_select_id_name_credit_score_from_custome",
					Query: "SELECT id, name, credit_score FROM customers ORDER BY credit_score DESC, id ASC LIMIT 5 OFFSET 5;",
				},
			},
		},
		{
			Name:        "healthcare",
			FixtureFile: "healthcare.sql",
			Cases: []SQLTestCase{
				{
					Name:  "q01_select_id_name_specialty_years_exp_from",
					Query: "SELECT id, name, specialty, years_exp FROM doctors ORDER BY years_exp DESC;",
				},
				{
					Name:  "q02_select_id_name_age_blood_type_from_patie",
					Query: "SELECT id, name, age, blood_type FROM patients WHERE age >= 50 ORDER BY age DESC;",
				},
				{
					Name:  "q03_select_id_patient_id_doctor_id_status_fr",
					Query: "SELECT id, patient_id, doctor_id, status FROM appointments WHERE status = 'COMPLETED' ORDER BY id ASC;",
				},
				{
					Name:  "q04_select_id_patient_id_medication_dosage_f",
					Query: "SELECT id, patient_id, medication, dosage FROM prescriptions WHERE medication = 'Amoxicillin' ORDER BY id ASC;",
				},
				{
					Name:  "q05_select_count_from_patients",
					Query: "SELECT count(*) FROM patients;",
				},
				{
					Name:  "q06_select_count_from_appointments_where_sta",
					Query: "SELECT count(*) FROM appointments WHERE status = 'SCHEDULED';",
				},
				{
					Name:  "q07_select_min_age_max_age_avg_age_from_pati",
					Query: "SELECT min(age), max(age), avg(age) FROM patients;",
				},
				{
					Name:  "q08_select_doctor_id_count_from_patients_gro",
					Query: "SELECT doctor_id, count(*) FROM patients GROUP BY doctor_id ORDER BY doctor_id ASC;",
				},
				{
					Name:  "q09_select_blood_type_count_from_patients_gr",
					Query: "SELECT blood_type, count(*) FROM patients GROUP BY blood_type ORDER BY blood_type ASC;",
				},
				{
					Name:  "q10_select_patients_id_patients_name_doctors",
					Query: "SELECT patients.id, patients.name, doctors.name FROM patients INNER JOIN doctors ON patients.doctor_id = doctors.id ORDER BY patients.id ASC;",
				},
				{
					Name:  "q11_select_appointments_id_patients_name_doc",
					Query: "SELECT appointments.id, patients.name, doctors.name, appointments.status FROM appointments INNER JOIN patients ON appointments.patient_id = patients.id INNER JOIN doctors ON appointments.doctor_id = doctors.id ORDER BY appointments.id ASC;",
				},
				{
					Name:  "q12_select_patients_id_patients_name_prescri",
					Query: "SELECT patients.id, patients.name, prescriptions.medication FROM patients INNER JOIN prescriptions ON patients.id = prescriptions.patient_id ORDER BY patients.id ASC;",
				},
				{
					Name:  "q13_select_id_name_age_from_patients_where_a",
					Query: "SELECT id, name, age FROM patients WHERE age > 30 AND blood_type = 'A+' ORDER BY id ASC;",
				},
				{
					Name:  "q14_select_id_name_age_from_patients_where_b",
					Query: "SELECT id, name, age FROM patients WHERE blood_type = 'O+' OR blood_type = 'O-' ORDER BY id ASC;",
				},
				{
					Name:  "q15_select_id_name_age_from_patients_order_b",
					Query: "SELECT id, name, age FROM patients ORDER BY age DESC, id ASC LIMIT 5;",
				},
				{
					Name:  "q16_select_id_name_age_from_patients_order_b",
					Query: "SELECT id, name, age FROM patients ORDER BY age DESC, id ASC LIMIT 5 OFFSET 5;",
				},
			},
		},
		{
			Name:        "logistics",
			FixtureFile: "logistics.sql",
			Cases: []SQLTestCase{
				{
					Name:  "q01_select_id_location_capacity_from_warehou",
					Query: "SELECT id, location, capacity FROM warehouses ORDER BY capacity DESC;",
				},
				{
					Name:  "q02_select_id_name_country_from_suppliers_or",
					Query: "SELECT id, name, country FROM suppliers ORDER BY id ASC;",
				},
				{
					Name:  "q03_select_id_item_name_quantity_unit_cost_f",
					Query: "SELECT id, item_name, quantity, unit_cost FROM inventory WHERE quantity >= 500 ORDER BY quantity DESC;",
				},
				{
					Name:  "q04_select_id_inventory_id_origin_destinatio",
					Query: "SELECT id, inventory_id, origin, destination, status FROM shipments WHERE status = 'DELIVERED' ORDER BY id ASC;",
				},
				{
					Name:  "q05_select_count_from_inventory",
					Query: "SELECT count(*) FROM inventory;",
				},
				{
					Name:  "q06_select_count_from_shipments_where_status",
					Query: "SELECT count(*) FROM shipments WHERE status = 'IN_TRANSIT';",
				},
				{
					Name:      "q07_select_min_unit_cost_max_unit_cost_avg_u",
					Query:     "SELECT min(unit_cost), max(unit_cost), avg(unit_cost) FROM inventory;",
					KnownDiff: knownDiffFloat32,
				},
				{
					Name:  "q08_select_sum_quantity_from_inventory",
					Query: "SELECT sum(quantity) FROM inventory;",
				},
				{
					Name:  "q09_select_warehouse_id_count_from_inventory",
					Query: "SELECT warehouse_id, count(*) FROM inventory GROUP BY warehouse_id ORDER BY warehouse_id ASC;",
				},
				{
					Name:  "q10_select_supplier_id_count_from_inventory",
					Query: "SELECT supplier_id, count(*) FROM inventory GROUP BY supplier_id ORDER BY supplier_id ASC;",
				},
				{
					Name:  "q11_select_inventory_id_inventory_item_name",
					Query: "SELECT inventory.id, inventory.item_name, warehouses.location FROM inventory INNER JOIN warehouses ON inventory.warehouse_id = warehouses.id ORDER BY inventory.id ASC;",
				},
				{
					Name:  "q12_select_inventory_id_inventory_item_name",
					Query: "SELECT inventory.id, inventory.item_name, suppliers.name FROM inventory INNER JOIN suppliers ON inventory.supplier_id = suppliers.id ORDER BY inventory.id ASC;",
				},
				{
					Name:  "q13_select_shipments_id_inventory_item_name",
					Query: "SELECT shipments.id, inventory.item_name, shipments.destination, shipments.status FROM shipments INNER JOIN inventory ON shipments.inventory_id = inventory.id ORDER BY shipments.id ASC;",
				},
				{
					Name:  "q14_select_id_item_name_unit_cost_from_inven",
					Query: "SELECT id, item_name, unit_cost FROM inventory WHERE unit_cost > 20.00 AND quantity < 1000 ORDER BY id ASC;",
				},
				{
					Name:  "q15_select_id_item_name_quantity_from_invent",
					Query: "SELECT id, item_name, quantity FROM inventory WHERE quantity > 1000 OR unit_cost > 100.00 ORDER BY id ASC;",
				},
				{
					Name:  "q16_select_id_item_name_quantity_from_invent",
					Query: "SELECT id, item_name, quantity FROM inventory ORDER BY quantity DESC LIMIT 5;",
				},
				{
					Name:  "q17_select_id_item_name_quantity_from_invent",
					Query: "SELECT id, item_name, quantity FROM inventory ORDER BY quantity DESC LIMIT 5 OFFSET 5;",
				},
			},
		},
		{
			Name:        "streaming",
			FixtureFile: "streaming.sql",
			Cases: []SQLTestCase{
				{
					Name:  "q01_select_id_title_genre_release_year_from",
					Query: "SELECT id, title, genre, release_year FROM shows ORDER BY id ASC;",
				},
				{
					Name:  "q02_select_id_show_id_title_duration_min_fro",
					Query: "SELECT id, show_id, title, duration_min FROM episodes WHERE duration_min >= 50 ORDER BY duration_min DESC, id ASC;",
				},
				{
					Name:  "q03_select_id_username_plan_monthly_fee_from",
					Query: "SELECT id, username, plan, monthly_fee FROM subscribers WHERE plan = 'PREMIUM' ORDER BY id ASC;",
				},
				{
					Name:  "q04_select_id_subscriber_id_episode_id_compl",
					Query: "SELECT id, subscriber_id, episode_id, completed FROM watch_history WHERE completed = true ORDER BY id ASC;",
				},
				{
					Name:  "q05_select_count_from_subscribers",
					Query: "SELECT count(*) FROM subscribers;",
				},
				{
					Name:  "q06_select_count_from_episodes_where_show_id",
					Query: "SELECT count(*) FROM episodes WHERE show_id = 4;",
				},
				{
					Name:  "q07_select_min_duration_min_max_duration_min",
					Query: "SELECT min(duration_min), max(duration_min), avg(duration_min) FROM episodes;",
				},
				{
					Name:  "q08_select_sum_monthly_fee_from_subscribers",
					Query: "SELECT sum(monthly_fee) FROM subscribers;",
				},
				{
					Name:  "q09_select_plan_count_from_subscribers_group",
					Query: "SELECT plan, count(*) FROM subscribers GROUP BY plan ORDER BY plan ASC;",
				},
				{
					Name:  "q10_select_genre_count_from_shows_group_by_g",
					Query: "SELECT genre, count(*) FROM shows GROUP BY genre ORDER BY genre ASC;",
				},
				{
					Name:  "q11_select_episodes_id_episodes_title_shows",
					Query: "SELECT episodes.id, episodes.title, shows.title FROM episodes INNER JOIN shows ON episodes.show_id = shows.id ORDER BY episodes.id ASC;",
				},
				{
					Name:  "q12_select_watch_history_id_subscribers_user",
					Query: "SELECT watch_history.id, subscribers.username, episodes.title FROM watch_history INNER JOIN subscribers ON watch_history.subscriber_id = subscribers.id INNER JOIN episodes ON watch_history.episode_id = episodes.id ORDER BY watch_history.id ASC;",
				},
				{
					Name:  "q13_select_id_username_monthly_fee_from_subs",
					Query: "SELECT id, username, monthly_fee FROM subscribers WHERE monthly_fee > 10.00 AND plan = 'STANDARD' ORDER BY id ASC;",
				},
				{
					Name:  "q14_select_id_title_duration_min_from_episod",
					Query: "SELECT id, title, duration_min FROM episodes WHERE show_id = 1 OR show_id = 3 ORDER BY id ASC;",
				},
				{
					Name:  "q15_select_id_username_monthly_fee_from_subs",
					Query: "SELECT id, username, monthly_fee FROM subscribers ORDER BY monthly_fee DESC, id ASC LIMIT 5;",
				},
				{
					Name:  "q16_select_id_username_monthly_fee_from_subs",
					Query: "SELECT id, username, monthly_fee FROM subscribers ORDER BY monthly_fee DESC, id ASC LIMIT 5 OFFSET 5;",
				},
			},
		},
		{
			Name:        "airlines",
			FixtureFile: "airlines.sql",
			Cases: []SQLTestCase{
				{
					Name:  "q01_select_id_code_name_city_from_airports_o",
					Query: "SELECT id, code, name, city FROM airports ORDER BY id ASC;",
				},
				{
					Name:  "q02_select_id_flight_num_flight_date_status",
					Query: "SELECT id, flight_num, flight_date, status FROM flights WHERE status = 'ON_TIME' ORDER BY id ASC;",
				},
				{
					Name:  "q03_select_id_name_passport_nationality_from",
					Query: "SELECT id, name, passport, nationality FROM passengers WHERE nationality = 'USA' ORDER BY id ASC;",
				},
				{
					Name:  "q04_select_id_flight_id_passenger_id_price_f",
					Query: "SELECT id, flight_id, passenger_id, price FROM tickets WHERE price >= 500.00 ORDER BY price DESC, id ASC;",
				},
				{
					Name:  "q05_select_count_from_passengers",
					Query: "SELECT count(*) FROM passengers;",
				},
				{
					Name:  "q06_select_count_from_flights_where_origin_i",
					Query: "SELECT count(*) FROM flights WHERE origin_id = 1;",
				},
				{
					Name:  "q07_select_min_price_max_price_avg_price_fro",
					Query: "SELECT min(price), max(price), avg(price) FROM tickets;",
				},
				{
					Name:  "q08_select_sum_price_from_tickets",
					Query: "SELECT sum(price) FROM tickets;",
				},
				{
					Name:  "q09_select_status_count_from_flights_group_b",
					Query: "SELECT status, count(*) FROM flights GROUP BY status ORDER BY status ASC;",
				},
				{
					Name:  "q10_select_nationality_count_from_passengers",
					Query: "SELECT nationality, count(*) FROM passengers GROUP BY nationality ORDER BY nationality ASC;",
				},
				{
					Name:  "q11_select_flights_id_flights_flight_num_air",
					Query: "SELECT flights.id, flights.flight_num, airports.code FROM flights INNER JOIN airports ON flights.origin_id = airports.id ORDER BY flights.id ASC;",
				},
				{
					Name:  "q12_select_tickets_id_passengers_name_flight",
					Query: "SELECT tickets.id, passengers.name, flights.flight_num, tickets.price FROM tickets INNER JOIN passengers ON tickets.passenger_id = passengers.id INNER JOIN flights ON tickets.flight_id = flights.id ORDER BY tickets.id ASC;",
				},
				{
					Name:  "q13_select_id_flight_num_from_flights_where",
					Query: "SELECT id, flight_num FROM flights WHERE origin_id = 1 AND status = 'ON_TIME' ORDER BY id ASC;",
				},
				{
					Name:  "q14_select_id_flight_num_from_flights_where",
					Query: "SELECT id, flight_num FROM flights WHERE origin_id = 2 OR dest_id = 2 ORDER BY id ASC;",
				},
				{
					Name:  "q15_select_id_flight_num_flight_date_from_fl",
					Query: "SELECT id, flight_num, flight_date FROM flights ORDER BY flight_date ASC, id ASC LIMIT 5;",
				},
				{
					Name:  "q16_select_id_flight_num_flight_date_from_fl",
					Query: "SELECT id, flight_num, flight_date FROM flights ORDER BY flight_date ASC, id ASC LIMIT 5 OFFSET 5;",
				},
			},
		},
		{
			Name:        "iot_sensors",
			FixtureFile: "iot_sensors.sql",
			Cases: []SQLTestCase{
				{
					Name:  "q01_select_id_building_floor_from_locations",
					Query: "SELECT id, building, floor FROM locations ORDER BY id ASC;",
				},
				{
					Name:  "q02_select_id_location_id_device_type_active",
					Query: "SELECT id, location_id, device_type, active FROM devices WHERE active = true ORDER BY id ASC;",
				},
				{
					Name:  "q03_select_id_device_id_sensor_type_reading",
					Query: "SELECT id, device_id, sensor_type, reading_val FROM readings WHERE sensor_type = 'TEMPERATURE' ORDER BY reading_val DESC;",
				},
				{
					Name:  "q04_select_id_device_id_severity_message_fro",
					Query: "SELECT id, device_id, severity, message FROM alerts WHERE severity = 'HIGH' ORDER BY id ASC;",
				},
				{
					Name:  "q05_select_count_from_devices",
					Query: "SELECT count(*) FROM devices;",
				},
				{
					Name:  "q06_select_count_from_readings_where_sensor",
					Query: "SELECT count(*) FROM readings WHERE sensor_type = 'TEMPERATURE';",
				},
				{
					Name:      "q07_select_min_reading_val_max_reading_val_a",
					Query:     "SELECT min(reading_val), max(reading_val), avg(reading_val) FROM readings WHERE sensor_type = 'TEMPERATURE';",
					KnownDiff: knownDiffFloat32,
				},
				{
					Name:  "q08_select_sensor_type_count_from_readings_g",
					Query: "SELECT sensor_type, count(*) FROM readings GROUP BY sensor_type ORDER BY sensor_type ASC;",
				},
				{
					Name:  "q09_select_severity_count_from_alerts_group",
					Query: "SELECT severity, count(*) FROM alerts GROUP BY severity ORDER BY severity ASC;",
				},
				{
					Name:  "q10_select_devices_id_devices_device_type_lo",
					Query: "SELECT devices.id, devices.device_type, locations.building, locations.floor FROM devices INNER JOIN locations ON devices.location_id = locations.id ORDER BY devices.id ASC;",
				},
				{
					Name:  "q11_select_readings_id_devices_device_type_r",
					Query: "SELECT readings.id, devices.device_type, readings.sensor_type, readings.reading_val FROM readings INNER JOIN devices ON readings.device_id = devices.id ORDER BY readings.id ASC;",
				},
				{
					Name:  "q12_select_alerts_id_devices_device_type_ale",
					Query: "SELECT alerts.id, devices.device_type, alerts.severity, alerts.message FROM alerts INNER JOIN devices ON alerts.device_id = devices.id ORDER BY alerts.id ASC;",
				},
				{
					Name:  "q13_select_id_device_type_model_from_devices",
					Query: "SELECT id, device_type, model FROM devices WHERE active = true AND location_id = 1 ORDER BY id ASC;",
				},
				{
					Name:  "q14_select_id_device_type_model_from_devices",
					Query: "SELECT id, device_type, model FROM devices WHERE location_id = 2 OR location_id = 3 ORDER BY id ASC;",
				},
				{
					Name:  "q15_select_id_device_id_reading_val_from_rea",
					Query: "SELECT id, device_id, reading_val FROM readings ORDER BY reading_val DESC LIMIT 5;",
				},
				{
					Name:  "q16_select_id_device_id_reading_val_from_rea",
					Query: "SELECT id, device_id, reading_val FROM readings ORDER BY reading_val DESC LIMIT 5 OFFSET 5;",
				},
			},
		},
	}
}
